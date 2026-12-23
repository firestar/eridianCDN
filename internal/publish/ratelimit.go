package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// Rate limits (package E, contract section 10.4). Not built: nothing is
// limited.

const rateLimitBuilt = false

// rateRule is rate_limit as compiled for one service.
type rateRule struct{}

func compileRate(sv *apiv1.NodeService) (*rateRule, error) { return nil, sv.RateLimit.Validate() }

// checkRate is step 10. Buckets belong to the Edge, not to the compiled
// rule, or every snapshot would reset them.
func (e *Edge) checkRate(w http.ResponseWriter, r *http.Request, st *reqState) bool { return false }

func previewRateLimit(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }

// rateLimiter holds the buckets.
type rateLimiter struct{}
