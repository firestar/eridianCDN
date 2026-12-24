package routing

import (
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
)

// CORS on lookups (package B, contract sections 4.6 and 7.3). A browser
// follows a lookup's redirect from a script only when the redirect itself
// has CORS headers, and sends preflights to the lookup.

// corsPreflight answers a preflight for a route with cors; true: it did.
// corsHeaders has set the headers.
func corsPreflight(w http.ResponseWriter, r *http.Request, rt *apiv1.NodeRoute) bool {
	if rt.CORS == nil || !publish.IsPreflight(r) {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// corsHeaders adds the CORS headers of a route with cors to every answer,
// before its status is written.
func corsHeaders(w http.ResponseWriter, r *http.Request, rt *apiv1.NodeRoute) {
	if rt.CORS != nil {
		publish.SetCORS(w.Header(), r, rt.CORS)
	}
}
