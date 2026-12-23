package routing

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// CORS on lookups (package B, contract sections 4.6 and 7.3). A browser
// follows a lookup's redirect from a script only when the redirect itself
// has CORS headers, and sends preflights to the lookup. Not built: nothing
// is answered or added.

// corsPreflight answers a preflight for a route with cors; true: it did.
func corsPreflight(w http.ResponseWriter, r *http.Request, rt *apiv1.NodeRoute) bool { return false }

// corsHeaders adds the CORS headers of a route with cors to every other
// answer, before its status is written.
func corsHeaders(w http.ResponseWriter, r *http.Request, rt *apiv1.NodeRoute) {}
