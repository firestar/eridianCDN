package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Signed URLs (package D, contract section 9). Not built: edges do not
// report the feature and refuse services that need it, so no step below
// runs for one.

const signedURLsBuilt = false

// signingRules are signed_urls as compiled for one service.
type signingRules struct{}

func compileSigning(sv *apiv1.NodeService) (*signingRules, error) {
	if sv.SignedURLs == nil {
		return nil, nil
	}
	if err := sv.SignedURLs.Validate(); err != nil {
		return nil, err
	}
	return &signingRules{}, nil
}

// URLKeys gives the signing keys this edge holds, by credential ID
// (nodesettings, memory only).
type URLKeys interface {
	URLKey(id string) (key []byte, ok bool)
}

// signingReady says why a service with signed URLs cannot be served now
// ("" = it can). It is part of the gate, so lookups choose another edge.
func (e *Edge) signingReady(rt *route) string {
	return "this edge has no signing keys for this service"
}

// checkSignature is step 15. On success it sets st.expires and takes the
// signature parameters out of st.query. Paths with an encoded slash were
// refused before (checkEncodedSlash).
func (e *Edge) checkSignature(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if st.rt.svc.SignedURLs == nil {
		return false
	}
	// Not reached while the feature is not built; never serve unsigned.
	e.refuse(w, st, "signature_missing", "this link is not signed")
	return true
}

// checkURLKeys checks on a write that signed_urls.key_ids name stored
// signing keys.
func checkURLKeys(r *store.ReadTx, sv *apiv1.Service) error { return nil }

func previewSignedURLs(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
