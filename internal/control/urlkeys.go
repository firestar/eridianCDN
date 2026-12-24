package control

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

// Signing keys of signed URLs (package D, contract section 9.4). Snapshots
// carry references only; edges fetch the keys over the node listener and
// keep them in memory. The controller answers only the references in the
// edge's current snapshot, so an edge that stops serving a service, is held
// or is revoked gets nothing.

// readURLKeys lists the stored signing keys (metadata only) by ID.
func readURLKeys(r *store.ReadTx) (map[string]apiv1.NodeURLKey, error) {
	out := map[string]apiv1.NodeURLKey{}
	err := listAll(r, apiv1.ResourceStoredCredential, func(res store.Resource) error {
		var sc apiv1.StoredCredential
		if json.Unmarshal(res.Data, &sc) == nil && sc.Kind == apiv1.CredentialKindURLSigning {
			out[res.ID] = apiv1.NodeURLKey{ID: res.ID, Revision: res.Revision}
		}
		return nil
	})
	return out, err
}

// urlKeyRefs lists the signing keys a node's delivered services use, in ID
// order. They are part of the snapshot hash, so a new revision of a key
// reaches the edges.
//
// An edge rejects a snapshot with more than MaxNodeURLKeys of them, and with
// it every change of its other services. Saving a service checks the limit,
// but moving servers between groups and sites can pass it: then services are
// left out whole, the later ones in ID order, and answer 503 there
// (servicesWithoutKeys).
func urlKeyRefs(services []apiv1.NodeService, keys map[string]apiv1.NodeURLKey) []apiv1.NodeURLKey {
	var out []apiv1.NodeURLKey
	seen := map[string]bool{}
	signed := make([]*apiv1.NodeService, 0, len(services))
	for i := range services {
		if services[i].SignedURLs != nil {
			signed = append(signed, &services[i])
		}
	}
	slices.SortStableFunc(signed, func(a, b *apiv1.NodeService) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	for _, sv := range signed {
		var add []apiv1.NodeURLKey
		for _, id := range sv.SignedURLs.KeyIDs {
			if k, ok := keys[id]; ok && !seen[id] && !slices.Contains(add, k) {
				add = append(add, k)
			}
		}
		if len(out)+len(add) > apiv1.MaxNodeURLKeys {
			continue
		}
		for _, k := range add {
			seen[k.ID] = true
		}
		out = append(out, add...)
	}
	slices.SortFunc(out, func(a, b apiv1.NodeURLKey) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// servicesWithoutKeys lists the services of snap whose signing keys
// urlKeyRefs left out, given the stored keys.
func servicesWithoutKeys(snap *apiv1.ClusterSnapshot, keys map[string]apiv1.NodeURLKey) []string {
	if len(snap.URLKeys) < apiv1.MaxNodeURLKeys-apiv1.MaxURLKeys+1 {
		return nil // there was room for every service
	}
	have := make(map[string]bool, len(snap.URLKeys))
	for _, k := range snap.URLKeys {
		have[k.ID] = true
	}
	var out []string
	for i := range snap.Services {
		sv := &snap.Services[i]
		if sv.SignedURLs != nil && slices.ContainsFunc(sv.SignedURLs.KeyIDs, func(id string) bool { return keys[id].ID != "" && !have[id] }) {
			out = append(out, sv.ServiceID)
		}
	}
	return out
}

// noteURLKeysLocked logs a node that got too many signing keys: once, until
// it fits again. Held edges have no keys and are not over the limit.
func (ns *nodeState) noteURLKeysLocked(s *Service, snap *apiv1.ClusterSnapshot, keys map[string]apiv1.NodeURLKey) {
	left := servicesWithoutKeys(snap, keys)
	if over := len(left) > 0; over != ns.keysOver {
		ns.keysOver = over
		if over {
			s.log.Error("too many signing keys for one server; it cannot serve all its services with signed URLs", "node_id", ns.id,
				"limit", apiv1.MaxNodeURLKeys, "services", len(left), "first", left[0])
		}
	}
}

// allowedURLKeys are the references in node id's current snapshot (only
// approved nodes).
func (s *Service) allowedURLKeys(id string) map[string]apiv1.NodeURLKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.snap == nil || ns.snap.Node.Membership != apiv1.MembershipApproved {
		return nil
	}
	out := make(map[string]apiv1.NodeURLKey, len(ns.snap.URLKeys))
	for _, k := range ns.snap.URLKeys {
		out[k.ID] = k
	}
	return out
}

// FetchURLKeys answers an edge's fetch: the requested keys its current
// snapshot references.
func (s *Service) FetchURLKeys(ctx context.Context, nodeID string, req apiv1.URLKeyFetch) (apiv1.URLKeyBundle, error) {
	out := apiv1.URLKeyBundle{Schema: apiv1.SchemaURLKeyBundle, Keys: []apiv1.URLKeyMaterial{}}
	if s.opts.URLKey == nil {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "signing keys are not available on this controller")
	}
	allowed, seen := s.allowedURLKeys(nodeID), map[string]bool{}
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		ref, ok := allowed[id]
		if !ok {
			out.Missing = append(out.Missing, id)
			continue
		}
		key, err := s.opts.URLKey(ctx, id)
		if err != nil {
			s.log.Warn("stored signing key unreadable", "credential", id, "node_id", nodeID, "err", err)
			out.Missing = append(out.Missing, id)
			continue
		}
		out.Keys = append(out.Keys, apiv1.URLKeyMaterial{ID: id, Revision: ref.Revision, Key: urlsign.FormatKey(key)})
	}
	s.log.Info("signing keys delivered", "node_id", nodeID, "count", len(out.Keys), "refused", len(out.Missing))
	return out, nil
}

// maxURLKeyFetch holds MaxNodeURLKeys IDs.
const maxURLKeyFetch = 128 << 10

// nodeURLKeyRoutes registers on the node listener:
//
//	POST /node/v1/url-keys  eridian.url_key_fetch/v1 -> eridian.url_key_bundle/v1
func (s *Service) nodeURLKeyRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	mux.Handle("POST /node/v1/url-keys", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		var req apiv1.URLKeyFetch
		if err := readJSONLimit(w, r, maxURLKeyFetch, apiv1.SchemaURLKeyFetch, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		out, err := s.FetchURLKeys(r.Context(), n.ID, req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
	})))
}

// FetchURLKeys fetches signing keys the applied snapshot references (node
// side).
func (a *Agent) FetchURLKeys(ctx context.Context, ids []string) (apiv1.URLKeyBundle, error) {
	var out apiv1.URLKeyBundle
	err := a.post(ctx, "/node/v1/url-keys", apiv1.URLKeyFetch{Schema: apiv1.SchemaURLKeyFetch, IDs: ids}, &out, apiv1.SchemaURLKeyBundle)
	return out, err
}
