package control

import (
	"encoding/json"
	"slices"
	"strings"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// pendingShareActions lists the pending share actions (card 24) by
// ShareMemberID, oldest first, at most MaxNodeShareActions per
// membership. Each is delivered with its member's snapshot until the
// member reports an outcome (shares.Service.RecordActionResults).
func pendingShareActions(r *store.ReadTx) (map[string][]apiv1.ShareAction, error) {
	type item struct {
		rec apiv1.ShareActionRecord
		key string
	}
	var all []item
	err := listAll(r, apiv1.ResourceShareAction, func(res store.Resource) error {
		var rec apiv1.ShareActionRecord
		if json.Unmarshal(res.Data, &rec) != nil || rec.State != apiv1.ActionPending || rec.Validate() != nil {
			return nil // one bad record must not block every snapshot
		}
		all = append(all, item{rec, apiv1.ShareMemberID(rec.NodeID, rec.ShareID)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b item) int {
		if c := a.rec.CreatedAt.Compare(b.rec.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.rec.Action.ID, b.rec.Action.ID)
	})
	out := map[string][]apiv1.ShareAction{}
	for _, it := range all {
		if len(out[it.key]) < apiv1.MaxNodeShareActions {
			out[it.key] = append(out[it.key], it.rec.Action)
		}
	}
	return out, nil
}
