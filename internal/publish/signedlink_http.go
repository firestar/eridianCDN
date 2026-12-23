package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/secrets"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

// Creating signed links and keeping their keys (package D, contract
// sections 9.4 and 9.5).

// RegisterURLKeys adds the stored credential kind edge.url_signing to sec
// and reads the keys of new links from there. Creating a key needs a fresh
// password (and MFA code) like every stored credential. The key of a
// service cannot be replaced or deleted while it is in use: that would
// break every link at once; rotation adds a second key instead.
func (s *Service) RegisterURLKeys(sec *secrets.Service) {
	s.urlKeys = sec
	sec.Register(secrets.Kind{Name: apiv1.CredentialKindURLSigning, Prepare: prepareURLKey, UsedBy: urlKeyUsers, KeepInUse: true})
}

type urlKeyData struct {
	Key string `json:"key"`
}

// prepareURLKey validates {"key": base64url, 32-64 bytes}; errors never
// contain the key.
func prepareURLKey(data json.RawMessage) ([]byte, error) {
	var d urlKeyData
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&d) != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, `data must be an object with the text field "key"`).WithField("data")
	}
	key, err := urlsign.ParseKey(d.Key)
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, err.Error()).WithField("data.key")
	}
	return json.Marshal(urlKeyData{Key: urlsign.FormatKey(key)})
}

// URLSigningKey reads signing key id: for new links, and for the edges that
// use it (control.Options.URLKey).
func (s *Service) URLSigningKey(ctx context.Context, id string) ([]byte, error) {
	if s.urlKeys == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "signing keys are not available on this controller")
	}
	b, err := s.urlKeys.Read(ctx, id, apiv1.CredentialKindURLSigning)
	if err != nil {
		return nil, err
	}
	return openURLKey(b)
}

// openURLKey is the key in what prepareURLKey stored.
func openURLKey(b []byte) ([]byte, error) {
	var d urlKeyData
	if json.Unmarshal(b, &d) != nil {
		return nil, apiv1.NewError(apiv1.CodeInternal, "stored signing key is unreadable")
	}
	key, err := urlsign.ParseKey(d.Key)
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInternal, "stored signing key is unreadable")
	}
	return key, nil
}

// CreateSignedLink makes a link to service id. The audit event has neither
// the URL nor the signature, nor the query, which may hold secrets of its
// own.
func (s *Service) CreateSignedLink(ctx context.Context, actor apiv1.Actor, id string, req apiv1.SignedLinkRequest) (apiv1.SignedLink, error) {
	var out apiv1.SignedLink
	if err := req.Validate(); err != nil {
		return out, err
	}
	invalid := func(field, msg string) error { return apiv1.NewError(apiv1.CodeInvalidArgument, msg).WithField(field) }
	sv, err := s.GetService(ctx, id)
	if err != nil {
		return out, err
	}
	if sv.SignedURLs == nil {
		return out, apiv1.NewError(apiv1.CodeFailedPrecondition, "this service does not use signed URLs").
			WithField("signed_urls").WithDetail("reason", "not_signed")
	}
	prefix := req.Scope == apiv1.SignedLinkPrefix
	if err := urlsign.CheckNewPath(req.Path, prefix); err != nil {
		return out, invalid("path", err.Error())
	}
	if !strings.HasPrefix(req.Path, sv.PathPrefix) {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "path must start with the service's path prefix %s", sv.PathPrefix).WithField("path")
	}
	if err := urlsign.CheckNewQuery(req.Query); err != nil {
		return out, invalid("query", err.Error())
	}
	if req.ExpiresInSeconds > sv.SignedURLs.MaxLifetimeSeconds {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "links of this service may be valid for at most %d seconds", sv.SignedURLs.MaxLifetimeSeconds).
			WithField("expires_in_seconds")
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	hosts := slices.Clone(sv.Domains)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceZone, func(res store.Resource) (bool, error) {
			var z apiv1.ZoneRoute
			if json.Unmarshal(res.Data, &z) == nil && z.ServiceID == sv.ID {
				hosts = append(hosts, z.Hostname)
			}
			return true, nil
		})
	}); err != nil {
		return out, err
	}
	switch {
	case req.Host != "" && !slices.Contains(hosts, req.Host):
		return out, invalid("host", "host must be a domain of the service or the host name of one of its zones")
	case req.Host == "" && len(hosts) == 0:
		return out, invalid("host", "the service has no domain and no zone, so a link would lead nowhere")
	case req.Host == "":
		req.Host = hosts[0]
	}
	key, err := s.URLSigningKey(ctx, sv.SignedURLs.KeyIDs[0])
	if err != nil {
		return out, err
	}
	expires := s.now().Truncate(time.Second).Add(time.Duration(req.ExpiresInSeconds) * time.Second)
	l := urlsign.Link{ServiceID: sv.ID, Expires: expires.Unix(), Prefix: prefix, Path: req.Path, Query: req.Query}
	if req.ClientIP != "" {
		a, err := netip.ParseAddr(req.ClientIP)
		if err != nil {
			return out, invalid("client_ip", "client_ip must be one IPv4 or IPv6 address")
		}
		l.IP = urlsign.CanonicalIP(a)
	}
	scheme := "http"
	if slices.Contains(sv.Listeners, apiv1.ListenerHTTPS) {
		scheme = "https"
	}
	// No link without its audit record.
	if _, err := st.Append(ctx, apiv1.Event{Type: "service.link_created", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: sv.ID},
		Data: mustJSON(map[string]any{"name": sv.Name, "customer_id": sv.CustomerID, "path": req.Path, "scope": req.Scope, "host": req.Host,
			"expires_at": expires, "client_bound": l.IP != "", "key_id": sv.SignedURLs.KeyIDs[0]})}); err != nil {
		return out, err
	}
	return apiv1.SignedLink{Schema: apiv1.SchemaSignedLink, URL: scheme + "://" + req.Host + l.Target(key), ExpiresAt: expires}, nil
}

// signedLinkRoute registers
//
//	POST /api/v1/services/{id}/signed-links  eridian.signed_link_request/v1 -> 201 eridian.signed_link/v1 (service.edit)
func (s *Service) signedLinkRoute(mux *http.ServeMux, edit func(func(w http.ResponseWriter, r *http.Request) error) http.Handler) {
	mux.Handle("POST /api/v1/services/{id}/signed-links", edit(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "no-store")
		body, err := readBody(w, r)
		if err != nil {
			return err
		}
		var req apiv1.SignedLinkRequest
		if err := apiv1.Decode(body, apiv1.SchemaSignedLinkRequest, &req); err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if dec.Decode(&apiv1.SignedLinkRequest{}) != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "the request has a field that is not known; "+
				"known are path, query, scope, expires_in_seconds, client_ip and host").WithDetail("reason", "unknown_field")
		}
		p, _ := auth.PrincipalFrom(r.Context())
		link, err := s.CreateSignedLink(r.Context(), p.Actor(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusCreated, link)
		return nil
	}))
}
