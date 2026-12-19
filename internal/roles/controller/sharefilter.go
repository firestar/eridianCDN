package controller

import (
	"context"

	apiv1 "meridian/api/v1"
	"meridian/internal/shares"
)

// ShareMemberSet returns the node IDs of share's members (card 42c: the
// Network share filter keeps links between two of them). Unknown shares
// are not_found.
func ShareMemberSet(ctx context.Context, sh *shares.Service, share string) (map[string]bool, error) {
	if sh == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	out := map[string]bool{}
	after := ""
	for {
		page, next, err := sh.ListMembers(ctx, share, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, m := range page {
			out[m.NodeID] = true
		}
		if next == "" || len(page) == 0 {
			return out, nil
		}
		after = next
	}
}
