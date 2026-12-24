package publish

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// NodePlacements lists every service whose targets select node id (card
// 23, server detail), with the state Resolve would report for that node.
// Excluded selections are included so operators see why a node does not
// serve. Sorted by service name, then ID.
func (s *Service) NodePlacements(ctx context.Context, id string) ([]apiv1.NodeServicePlacement, error) {
	if err := validID(id, apiv1.PrefixNode, "id"); err != nil {
		return nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var (
		n        apiv1.NodeIdentity
		services []apiv1.Service
		members  = map[string]apiv1.ShareMember{} // by share ID
		pol      *EdgePolicy
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceNode, id)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		n.Revision = res.Revision
		if err := listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
			sv, err := decodeService(res)
			if err != nil {
				return false, err
			}
			if sel, _ := Selects(sv.Targets, n); sel {
				services = append(services, sv)
			}
			return true, nil
		}); err != nil {
			return err
		}
		if pol, _, err = s.edgePolicy(r, nil); err != nil {
			return err
		}
		for _, sv := range services {
			if _, ok := members[sv.Origin.ShareID]; ok {
				continue
			}
			res, err := r.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, sv.Origin.ShareID))
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				continue
			}
			if err != nil {
				return err
			}
			var m apiv1.ShareMember
			if err := json.Unmarshal(res.Data, &m); err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
			}
			members[sv.Origin.ShareID] = m
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.NodeServicePlacement, 0, len(services))
	for _, sv := range services {
		var mm map[string]apiv1.ShareMember
		if m, ok := members[sv.Origin.ShareID]; ok {
			mm = map[string]apiv1.ShareMember{n.ID: m}
		}
		res := pol.Resolve(sv, []apiv1.NodeIdentity{n}, mm, s.opts.Folder)
		if len(res.Targets) != 1 {
			continue
		}
		t := res.Targets[0]
		out = append(out, apiv1.NodeServicePlacement{Schema: apiv1.SchemaNodeServicePlacement, ServiceID: sv.ID,
			ServiceName: sv.Name, Domains: slices.Clone(sv.Domains), PathPrefix: sv.PathPrefix, ShareID: sv.Origin.ShareID,
			State: t.State, Delivered: t.Delivered, Path: t.Path})
	}
	slices.SortFunc(out, func(a, b apiv1.NodeServicePlacement) int {
		if a.ServiceName != b.ServiceName {
			if a.ServiceName < b.ServiceName {
				return -1
			}
			return 1
		}
		if a.ServiceID < b.ServiceID {
			return -1
		}
		if a.ServiceID > b.ServiceID {
			return 1
		}
		return 0
	})
	return out, nil
}

// NodeRoutes registers GET /api/v1/nodes/{id}/services
// (Page[eridian.node_service_placement/v1], every selecting service).
func (s *Service) NodeRoutes(mux *http.ServeMux, a *auth.Service) {
	mux.Handle("GET /api/v1/nodes/{id}/services", a.Require(auth.PermClusterRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		items, err := s.NodePlacements(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.NodeServicePlacement]{Items: items})
		return nil
	})))
}
