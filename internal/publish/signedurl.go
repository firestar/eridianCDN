package publish

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

// Signed URLs (package D, contract section 9). The format and its check are
// in internal/urlsign; signedlink_http.go makes links.

const signedURLsBuilt = true

// signingRules are signed_urls as compiled for one service.
type signingRules struct {
	keyIDs      []string
	maxLifetime time.Duration
}

func compileSigning(sv *apiv1.NodeService) (*signingRules, error) {
	if sv.SignedURLs == nil {
		return nil, nil
	}
	if err := sv.SignedURLs.Validate(); err != nil {
		return nil, err
	}
	return &signingRules{keyIDs: sv.SignedURLs.KeyIDs, maxLifetime: secs(sv.SignedURLs.MaxLifetimeSeconds)}, nil
}

// URLKeys gives the signing keys this edge holds, by credential ID
// (nodesettings, memory only).
type URLKeys interface {
	URLKey(id string) (key []byte, ok bool)
}

const noSigningKeys = "this edge has no signing keys for this service"

// signingKeys are the held keys of rt's service; all is false when some are
// still missing.
func (e *Edge) signingKeys(rt *route) (keys [][]byte, all bool) {
	if e.Keys == nil || rt.rules == nil || rt.rules.signing == nil {
		return nil, false
	}
	for _, id := range rt.rules.signing.keyIDs {
		if k, ok := e.Keys.URLKey(id); ok && len(k) >= urlsign.MinKeyLen {
			keys = append(keys, k)
		}
	}
	return keys, len(keys) == len(rt.rules.signing.keyIDs)
}

// signingReady says why a service with signed URLs cannot be served now
// ("" = it can). It is part of the gate, so lookups choose another edge.
// One key is enough: while a second one is being added (rotation) the links
// of the first keep working.
func (e *Edge) signingReady(rt *route) string {
	if keys, _ := e.signingKeys(rt); len(keys) == 0 {
		return noSigningKeys
	}
	return ""
}

var signatureTexts = map[urlsign.Reason]string{
	urlsign.Missing:      "this link is not signed",
	urlsign.Invalid:      "the signature of this link is not valid",
	urlsign.Expired:      "this link has expired",
	urlsign.TooLong:      "this link is valid for longer than this service allows",
	urlsign.WrongAddress: "this link was made for another address",
}

// checkSignature is step 15. On success it sets st.expires and takes the
// signature parameters out of st.query. Paths with an encoded slash were
// refused before (checkEncodedSlash).
func (e *Edge) checkSignature(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if st.rt.svc.SignedURLs == nil {
		return false
	}
	unready := func() bool {
		st.reason = "not_serving"
		w.Header().Set("Cache-Control", "no-store")
		unavailable(w, noSigningKeys)
		return true
	}
	keys, all := e.signingKeys(st.rt)
	if len(keys) == 0 { // gone since the gate
		return unready()
	}
	query, expires, why := urlsign.Verify(&urlsign.Request{ServiceID: st.rt.svc.ServiceID, PathPrefix: st.rt.svc.PathPrefix,
		MaxLifetime: st.rt.rules.signing.maxLifetime, Path: r.URL.Path, RawQuery: st.rawQuery, Client: st.clientAddr(r), Now: e.now()}, keys)
	switch {
	case why == urlsign.OK:
		st.query, st.expires = query, expires
		return false
	case why == urlsign.Invalid && !all:
		// Perhaps signed with the key this edge does not hold yet.
		return unready()
	}
	e.refuse(w, st, string(why), signatureTexts[why])
	return true
}

// ---- controller ----

// checkURLKeys checks on a write that signed_urls.key_ids name stored
// signing keys.
func checkURLKeys(r *store.ReadTx, sv *apiv1.Service) error {
	if sv.SignedURLs == nil {
		return nil
	}
	for i, id := range sv.SignedURLs.KeyIDs {
		field := fmt.Sprintf("signed_urls.key_ids[%d]", i)
		res, err := r.Get(apiv1.ResourceStoredCredential, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s does not exist", id).WithField(field)
		}
		if err != nil {
			return err
		}
		var sc apiv1.StoredCredential
		if json.Unmarshal(res.Data, &sc) != nil || sc.Kind != apiv1.CredentialKindURLSigning {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s is not a signing key (kind %s)", id, apiv1.CredentialKindURLSigning).
				WithField(field)
		}
	}
	return nil
}

func previewSignedURLs(in *previewInput) ([]apiv1.ValidationProblem, error) {
	sv := in.next
	if sv.SignedURLs == nil || !slices.Contains(sv.Listeners, apiv1.ListenerHTTP) || (sv.TLS != nil && sv.TLS.RedirectHTTP) {
		return nil, nil
	}
	return []apiv1.ValidationProblem{problemf(apiv1.SeverityWarning, "listeners", "signed_over_http",
		"signed links also work over plain HTTP, where anyone on the way can read and reuse them; use HTTPS only, or redirect HTTP to HTTPS")}, nil
}

// urlKeyUsers counts the services whose current version, or whose previous
// one while a rollout is active, uses signing key id.
func urlKeyUsers(r *store.ReadTx, id string) (int, error) {
	uses := func(sv *apiv1.Service) bool {
		return sv != nil && sv.SignedURLs != nil && slices.Contains(sv.SignedURLs.KeyIDs, id)
	}
	svcs, err := allServices(r)
	if err != nil {
		return 0, err
	}
	ro, err := ReadRollouts(r)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range svcs {
		a := ro[svcs[i].ID]
		if uses(&svcs[i]) || a != nil && uses(a.previous) {
			n++
		}
	}
	return n, nil
}
