package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// Compression (package A, contract section 6). Not built: every step below
// passes.

const compressionBuilt = false

// compressionPlan is compression as compiled for one service.
type compressionPlan struct{}

func compileCompression(sv *apiv1.NodeService) (*compressionPlan, error) {
	return nil, sv.Compression.Validate()
}

// writeVariant is step 18 for a body on disk: it answers with a compressed
// variant, a decoded body, 406 or 502, or reports false to send ent as it
// is. It runs for every service, because a stored Content-Encoding the
// client does not accept must be decoded (section 6.4).
func (e *Edge) writeVariant(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity) bool {
	return false
}

// relayDecoded is step 18 for an uncached origin answer. The headers to
// send are in w, the status is not written. True: it answered; the caller
// closes resp.Body.
func (e *Edge) relayDecoded(w http.ResponseWriter, r *http.Request, st *reqState, resp *http.Response) bool {
	return false
}

// passthroughEncoding is the Accept-Encoding an uncached request sends to
// the origin ("" = none, the origin answers uncompressed).
func passthroughEncoding(r *http.Request, svc *apiv1.NodeService) string { return "" }

// sweepVariants drops variants of purged or unpublished content; svcs are
// the proxy services by ID.
func (p *Proxy) sweepVariants(svcs map[string]*apiv1.NodeService) {}

func previewCompression(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
