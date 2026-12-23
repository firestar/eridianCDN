package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// Response headers (package B, contract section 7). Not built: every step
// below passes.

const headersBuilt = false

// headerPlan are the header settings as compiled for one service.
type headerPlan struct{}

func compileHeaders(sv *apiv1.NodeService) (*headerPlan, error) {
	return nil, sv.Headers.Validate(sv.Listeners, sv.OriginKind == apiv1.OriginProxy)
}

// wrapHeaders is step 19: it returns w, or a hookWriter that changes the
// headers when the status is written. It sits below every other writer
// except the access log's, so it sees refusals, redirects and content.
func (e *Edge) wrapHeaders(w http.ResponseWriter, r *http.Request, st *reqState) http.ResponseWriter {
	return w
}

// originHeaders picks what is sent of an origin's (or a cache entry's)
// headers. storedHeaders and relayedHeaders say what is kept.
func (e *Edge) originHeaders(st *reqState, h http.Header, names []string) http.Header {
	return pick(h, names)
}

func previewHeaders(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
