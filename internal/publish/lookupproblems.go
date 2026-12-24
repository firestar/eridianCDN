package publish

import (
	"encoding/json"
	"fmt"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// EdgeDecides reports whether only the edge may say what is at a path of sv
// (contract v47, section 4.6): it has protection or a redirect rule.
func EdgeDecides(sv *apiv1.Service) bool {
	return len(sv.Protections()) > 0 || slices.ContainsFunc(sv.Rules, func(r apiv1.PathRule) bool { return r.Redirect != nil })
}

// lookupProblems warn about lookups of next's zones that do not know
// NodeRoute.EdgeDecides. The content stays safe, but such a lookup still
// answers 404 itself for a file no edge has.
func (s *Service) lookupProblems(r *store.ReadTx, next *apiv1.Service, nodes []apiv1.NodeIdentity) ([]apiv1.ValidationProblem, error) {
	// Proxy routes never depend on which files exist.
	if s.opts.LookupReports == nil || next.Origin.IsProxy() || !EdgeDecides(next) {
		return nil, nil
	}
	lookups := map[string]bool{}
	if err := listAll(r, apiv1.ResourceZone, func(res store.Resource) (bool, error) {
		var z apiv1.ZoneRoute
		if err := json.Unmarshal(res.Data, &z); err != nil {
			return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
		}
		if z.ServiceID == next.ID {
			for _, id := range z.LookupNodeIDs {
				lookups[id] = true
			}
		}
		return true, nil
	}); err != nil {
		return nil, err
	}
	var old []string
	for _, n := range nodes {
		if !lookups[n.ID] || n.Membership != apiv1.MembershipApproved || !slices.Contains(n.Roles, apiv1.RoleLookup) {
			continue
		}
		if rep, known := s.opts.LookupReports(n.ID); known && !rep.Has(apiv1.LookupEdgeDecides) {
			old = append(old, n.Name)
		}
	}
	if len(old) == 0 {
		return nil, nil
	}
	field := "rules"
	if p := next.Protections(); len(p) > 0 {
		field = next.EdgeFeatureField(p[0])
	}
	return []apiv1.ValidationProblem{problemf(apiv1.SeverityWarning, field, "lookup_unsupported",
		"%s of this service's zones %s an older version: such a lookup still shows whether a file exists (redirect or 404), and redirect rules for missing files do not work through it: %s; upgrade %s first",
		lookupCount(len(old)), verb(len(old), "runs", "run"), names(old), itThem(len(old)))}, nil
}

func lookupCount(n int) string {
	if n == 1 {
		return "1 lookup"
	}
	return fmt.Sprintf("%d lookups", n)
}
