package publish

import (
	"encoding/json"
	"fmt"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// DecorateCacheShare sets, on the proxy services delivered to a node whose
// cache policy names a share (v43 cache to share), the node's membership
// of that share from its snapshot shares: the local folder and whether
// the membership sends changes. Services whose share the node is not a
// member of get none (the feature is off on that edge).
func DecorateCacheShare(svcs []apiv1.NodeService, shares []apiv1.NodeShare) {
	for i := range svcs {
		s := &svcs[i]
		s.CacheShare = nil
		if s.OriginKind != apiv1.OriginProxy || !s.Cache.ShareOn() {
			continue
		}
		j := slices.IndexFunc(shares, func(m apiv1.NodeShare) bool { return m.ShareID == s.Cache.Share.ShareID })
		if j < 0 || shares[j].Path == "" {
			continue
		}
		s.CacheShare = &apiv1.NodeCacheShare{ShareID: shares[j].ShareID, Path: shares[j].Path, Write: shares[j].Role.Sends()}
	}
}

// cacheShareWarnings are the draft preview warnings of a service with
// cache to share (v43): delivering edges that are not members of the
// share neither write nor read it, members without the agent role do not
// replicate it, and receive-only members read but never write.
func cacheShareWarnings(r *store.ReadTx, s apiv1.Service, nodes []apiv1.NodeIdentity) ([]apiv1.ValidationProblem, error) {
	if !s.Origin.IsProxy() || !s.Cache.ShareOn() {
		return nil, nil
	}
	share := s.Cache.Share.ShareID
	var out []apiv1.ValidationProblem
	warn := func(n apiv1.NodeIdentity, msg string) {
		out = append(out, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeFailedPrecondition, Field: "cache.share",
			Message: msg, Details: map[string]string{"node_id": n.ID, "share_id": share}})
	}
	for _, n := range nodes {
		if !Delivers(s, n, false) {
			continue
		}
		res, err := r.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, share))
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			warn(n, fmt.Sprintf("edge %s is not a member of share %s: it neither writes cached files to it nor serves from it", n.Name, share))
			continue
		}
		if err != nil {
			return nil, err
		}
		var m apiv1.ShareMember
		if err := json.Unmarshal(res.Data, &m); err != nil {
			return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
		}
		switch {
		case !slices.Contains(n.Roles, apiv1.RoleAgent):
			warn(n, fmt.Sprintf("edge %s has no agent role: share %s is not replicated there, so its cached files reach no other edge", n.Name, share))
		case !m.Role.Sends():
			warn(n, fmt.Sprintf("edge %s receives share %s only: it serves cached files from the share but never writes any", n.Name, share))
		}
	}
	return out, nil
}
