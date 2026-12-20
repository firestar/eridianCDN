// Package origincreds manages object-storage keys for proxy origins stored
// on the controller (card ST3; USER DECISION 2026-12-20, reversing card
// 26's "secrets never on the controller"). Keys are stored credentials of
// kind origin.s3 (internal/secrets: AES-256-GCM sealed, owner-only files,
// write-only through the API). Edges serving a service that references a
// credential get it over the mutual-TLS control connection (internal/
// control) and keep it in memory only. This package registers the kind
// (validation, which services use an entry), reads keys for the control
// stream, stores keys an edge uploads for an import request and serves
// the console/MCP listing (metadata only).
package origincreds

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/httpapi"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Service is the controller side of stored origin credentials.
type Service struct {
	src auth.StoreSource
	sec *secrets.Service
	ctl *control.Service
	log *slog.Logger
}

// New returns a Service; call Register after the settings kinds.
func New(src auth.StoreSource, sec *secrets.Service, ctl *control.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, sec: sec, ctl: ctl, log: log}
}

// Register registers kind origin.s3 with the secrets service (replacing
// the settings-only registration): keys are validated, and an entry is in
// use while a service endpoint names it by ID or by name.
func (s *Service) Register() {
	s.sec.Register(secrets.Kind{
		Name:    apiv1.CredentialKindOriginS3,
		Prepare: Prepare,
		UsedBy:  func(r *store.ReadTx, id string) (int, error) { return UsedBy(r, id) },
	})
}

// Prepare validates origin.s3 data (fields access_key_id,
// secret_access_key, optional session_token); errors name fields only.
func Prepare(data json.RawMessage) ([]byte, error) {
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data must be an object of text fields").WithField("data")
	}
	for k := range m {
		if k != "access_key_id" && k != "secret_access_key" && k != "session_token" {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is not a field of %s (fields: access_key_id, secret_access_key, session_token)",
				k, apiv1.CredentialKindOriginS3).WithField("data." + k)
		}
	}
	k := apiv1.OriginKeys{AccessKeyID: strings.TrimSpace(m["access_key_id"]), SecretAccessKey: strings.TrimSpace(m["secret_access_key"]),
		SessionToken: strings.TrimSpace(m["session_token"])}
	if k.AccessKeyID == "" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data.access_key_id is required").WithField("data.access_key_id")
	}
	if k.SecretAccessKey == "" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data.secret_access_key is required").WithField("data.secret_access_key")
	}
	if !k.Valid() {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data fields are too long").WithField("data")
	}
	return json.Marshal(k)
}

// servicesUsing lists the services whose endpoints name credential e by
// ID or by name.
func servicesUsing(r *store.ReadTx, e apiv1.StoredCredential) ([]string, error) {
	var out []string
	after := ""
	for {
		page, err := r.List(apiv1.ResourceService, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var sv apiv1.Service
			if json.Unmarshal(res.Data, &sv) != nil {
				continue
			}
			for _, ep := range sv.Origin.Endpoints {
				if ep.CredentialRef != "" && (ep.CredentialRef == e.ID || ep.CredentialRef == e.Name) {
					out = append(out, res.ID)
					break
				}
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// UsedBy counts services referencing stored credential id.
func UsedBy(r *store.ReadTx, id string) (int, error) {
	e, ok, err := secrets.Lookup(r, id)
	if err != nil || !ok {
		return 0, err
	}
	svcs, err := servicesUsing(r, e)
	return len(svcs), err
}

// Keys reads stored credential id's keys (control stream only).
func (s *Service) Keys(ctx context.Context, id string) (apiv1.OriginKeys, error) {
	b, err := s.sec.Read(ctx, id, apiv1.CredentialKindOriginS3)
	if err != nil {
		return apiv1.OriginKeys{}, err
	}
	var k apiv1.OriginKeys
	if err := json.Unmarshal(b, &k); err != nil {
		return apiv1.OriginKeys{}, apiv1.NewError(apiv1.CodeInternal, "stored origin credential is unreadable")
	}
	return k, nil
}

// Imported stores keys an edge uploaded for an import request as the
// requesting user (control.Options.OriginCredentialImported). A stored
// origin credential with the same name must not exist yet.
func (s *Service) Imported(ctx context.Context, actor apiv1.Actor, factor string, up apiv1.OriginCredentialUpload) (string, error) {
	st := s.src.Store()
	if st == nil {
		return "", apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	exists := false
	if err := st.View(ctx, func(r *store.ReadTx) error {
		list, err := storedList(r)
		for _, e := range list {
			exists = exists || e.Name == up.Name
		}
		return err
	}); err != nil {
		return "", err
	}
	if exists {
		return "", apiv1.Errorf(apiv1.CodeAlreadyExists, "a stored origin credential named %q exists; rotate it instead", up.Name)
	}
	data, _ := json.Marshal(up.OriginKeys)
	e, _, err := s.sec.Create(ctx, actor, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindOriginS3, Name: up.Name, Data: data}, factor)
	if err != nil {
		return "", err
	}
	s.log.Info("origin credential imported from edge", "name", up.Name, "credential", e.ID, "actor", actor.ID)
	return e.ID, nil
}

func storedList(r *store.ReadTx) ([]apiv1.StoredCredential, error) {
	var out []apiv1.StoredCredential
	after := ""
	for {
		page, err := r.List(apiv1.ResourceStoredCredential, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var e apiv1.StoredCredential
			if json.Unmarshal(res.Data, &e) == nil && e.Kind == apiv1.CredentialKindOriginS3 {
				e.ID, e.Revision = res.ID, res.Revision
				out = append(out, e)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// List returns the stored origin credentials with the services using them
// and the edges holding them, the file credential names edges report and
// the import requests. Never keys.
func (s *Service) List(ctx context.Context) (apiv1.OriginCredentialList, error) {
	out := apiv1.OriginCredentialList{Schema: apiv1.SchemaOriginCredentialList, Stored: []apiv1.OriginCredentialInfo{},
		Files: []apiv1.EdgeFileCredentials{}, Imports: []apiv1.OriginCredentialImportState{}}
	st := s.src.Store()
	if st == nil {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	edges := s.ctl.OriginCredentialEdges()
	err := st.View(ctx, func(r *store.ReadTx) error {
		list, err := storedList(r)
		if err != nil {
			return err
		}
		for _, e := range list {
			svcs, err := servicesUsing(r, e)
			if err != nil {
				return err
			}
			info := apiv1.OriginCredentialInfo{ID: e.ID, Name: e.Name, Revision: e.Revision, CreatedAt: e.CreatedAt, RotatedAt: e.RotatedAt,
				Services: svcs, Edges: edges[e.ID]}
			if info.Services == nil {
				info.Services = []string{}
			}
			if info.Edges == nil {
				info.Edges = []string{}
			}
			out.Stored = append(out.Stored, info)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	sort.Slice(out.Stored, func(i, j int) bool { return out.Stored[i].Name < out.Stored[j].Name })
	for id, rep := range s.ctl.NodeConfigs() {
		if len(rep.OriginCredentialNames) > 0 {
			out.Files = append(out.Files, apiv1.EdgeFileCredentials{NodeID: id, Names: slices.Clone(rep.OriginCredentialNames)})
		}
	}
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].NodeID < out.Files[j].NodeID })
	out.Imports = append(out.Imports, s.ctl.OriginImports()...)
	return out, nil
}

// RequestImport asks an edge to upload its file credential (after the
// caller re-authenticated).
func (s *Service) RequestImport(ctx context.Context, actor apiv1.Actor, factor string, req apiv1.OriginCredentialImport) (apiv1.OriginCredentialImportState, error) {
	if actor.Kind != apiv1.ActorUser {
		return apiv1.OriginCredentialImportState{}, apiv1.NewError(apiv1.CodePermissionDenied, "credentials are stored by users")
	}
	rep, ok := s.ctl.NodeConfig(req.NodeID)
	if !ok || !slices.Contains(rep.OriginCredentialNames, req.Name) {
		return apiv1.OriginCredentialImportState{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"node %s does not report a file credential named %q (it must be online and list it in edge.origin_credentials)", req.NodeID, req.Name).WithField("name")
	}
	st := s.src.Store()
	if st == nil {
		return apiv1.OriginCredentialImportState{}, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	exists := false
	if err := st.View(ctx, func(r *store.ReadTx) error {
		list, err := storedList(r)
		for _, e := range list {
			exists = exists || e.Name == req.Name
		}
		return err
	}); err != nil {
		return apiv1.OriginCredentialImportState{}, err
	}
	if exists {
		return apiv1.OriginCredentialImportState{}, apiv1.Errorf(apiv1.CodeAlreadyExists,
			"a stored origin credential named %q exists; rotate it instead", req.Name).WithField("name")
	}
	data, _ := json.Marshal(map[string]any{"node_id": req.NodeID, "name": req.Name, "factor": factor})
	if _, err := st.Append(ctx, apiv1.Event{Type: "origin_credential.import_requested", Source: apiv1.Source{Role: apiv1.RoleController},
		Actor: actor, Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: req.NodeID}, Data: data}); err != nil {
		return apiv1.OriginCredentialImportState{}, err
	}
	return s.ctl.RequestOriginUpload(ctx, req.NodeID, req.Name, actor, factor)
}

// Routes registers (behind auth.Service.Protect; session or API
// credential + CSRF):
//
//	GET  /api/v1/origin-credentials/stored  cluster.read  eridian.origin_credential_list/v1 (metadata only; GET /api/v1/origin-credentials is publish's name list)
//	POST /api/v1/origin-credentials/import  cluster.edit  eridian.origin_credential_import/v1 (+ password/code) -> import state
//
// Create, rotate and delete use /api/v1/credentials with kind origin.s3.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if err := f(w, r); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	mux.Handle("GET /api/v1/origin-credentials/stored", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.List(r.Context())
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, v)
		return nil
	}))
	mux.Handle("POST /api/v1/origin-credentials/import", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		if err := s.sec.Allowed(r, apiv1.CredentialKindOriginS3, true); err != nil {
			return err
		}
		var req apiv1.OriginCredentialImport
		body := http.MaxBytesReader(w, r.Body, 16<<10)
		dec := json.NewDecoder(body)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "malformed JSON")
		}
		if err := apiv1.Decode(raw, apiv1.SchemaOriginCredentialImport, &req); err != nil {
			return err
		}
		factor, err := s.sec.Reauthenticate(r, req.CredentialReauth)
		if err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		v, err := s.RequestImport(r.Context(), p.Actor(), factor, req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusAccepted, v)
		return nil
	}))
}
