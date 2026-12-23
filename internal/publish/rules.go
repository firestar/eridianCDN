package publish

import (
	"net/http"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Path rules (package F, contract section 11). Not built: no rule matches.

const pathRulesBuilt = false

// compiledRule is one path rule. Rules compare r.URL.Path, the decoded
// path, so another encoding of the same path does not avoid them.
type compiledRule struct{}

func compileRules(sv *apiv1.NodeService) ([]compiledRule, error) {
	return nil, apiv1.ValidatePathRules(sv.Rules, sv.PathPrefix, sv.Cache)
}

// applyRule is step 16: it sets st.rule and answers redirects.
func (e *Edge) applyRule(w http.ResponseWriter, r *http.Request, st *reqState) bool { return false }

// bypassCache reports a matched rule with cache mode bypass: neither read
// nor store.
func (st *reqState) bypassCache() bool { return false }

// ruleFreshness is freshness under the matched rule (nil: none); it decides
// what a fill or revalidation stores.
func ruleFreshness(rule *compiledRule, pol *apiv1.CachePolicy, h http.Header, now time.Time) (time.Duration, bool) {
	return freshness(pol, h, now)
}

// checkRuleLoops refuses redirects that lead back to a rule already used.
func checkRuleLoops(r *store.ReadTx, sv *apiv1.Service) error { return nil }

func previewRules(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
