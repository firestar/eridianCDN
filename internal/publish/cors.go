package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// CORS (package B, contract section 7.3; lookups: internal/routing/cors.go).
// Not built: every step below passes.

const corsBuilt = false

// corsPlan is cors as compiled for one service.
type corsPlan struct{}

func compileCORS(sv *apiv1.NodeService) (*corsPlan, error) { return nil, sv.CORS.Validate() }

// isPreflight reports whether r asks for permission before a cross-origin
// request.
func isPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != ""
}

// preflight is step 13. An OPTIONS request that gets here is a preflight of
// a service with cors; it must be answered and never reach the content.
func (e *Edge) preflight(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if r.Method != http.MethodOptions {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// varyIgnored reports request headers in an origin's Vary that do not split
// the cache, because the edge never forwards them. freshness and
// fillShareable use it.
func varyIgnored(name string) bool { return name == "" || name == "Accept-Encoding" }

func previewCORS(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
