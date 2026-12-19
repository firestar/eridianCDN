package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
	"meridian/internal/store"
)

// checkOriginAddrs refuses proxy endpoints whose URL names a non-public IP
// literal outside allow (card 26). Host names pass here: every edge checks
// the address it actually connects to.
func checkOriginAddrs(sv *apiv1.Service, allow []netip.Prefix) error {
	for i, e := range sv.Origin.Endpoints {
		a, err := netip.ParseAddr(apiv1.EndpointHost(e.URL))
		if err != nil {
			continue
		}
		if !apiv1.OriginAddrAllowed(a, allow) {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "origin address %s is not public; allow its network in controller.allow_origin_networks", a).
				WithField(fmt.Sprintf("origin.endpoints[%d].url", i))
		}
	}
	return nil
}

func decodeServiceCache(res store.Resource) (apiv1.ServiceCache, error) {
	var c apiv1.ServiceCache
	if err := json.Unmarshal(res.Data, &c); err != nil {
		return c, apiv1.Wrap(apiv1.CodeInternal, err, "decode service cache")
	}
	c.Revision = res.Revision
	return c, nil
}

// loadServiceCache returns id's purge state (zero state when none yet).
func loadServiceCache(r *store.ReadTx, id string) (apiv1.ServiceCache, bool, error) {
	res, err := r.Get(apiv1.ResourceServiceCache, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.ServiceCache{Schema: apiv1.SchemaServiceCache, ServiceID: id, Purges: []apiv1.CachePurge{}}, false, nil
	}
	if err != nil {
		return apiv1.ServiceCache{}, false, err
	}
	c, err := decodeServiceCache(res)
	return c, true, err
}

// deleteServiceCache drops id's purge state with the service (its entries
// are unreachable anyway: cache keys start with the service ID).
func deleteServiceCache(tx *store.Tx, actor apiv1.Actor, id string) error {
	c, ok, err := loadServiceCache(&tx.ReadTx, id)
	if err != nil || !ok {
		return err
	}
	_, err = tx.Delete(apiv1.ResourceServiceCache, id, c.Revision, store.Change{Actor: actor, Summary: "service cache state removed"})
	return err
}

// ReadServiceCaches returns every service's purge state by service ID (for
// snapshots, control.readState).
func ReadServiceCaches(r *store.ReadTx) (map[string]apiv1.ServiceCache, error) {
	out := map[string]apiv1.ServiceCache{}
	err := listAll(r, apiv1.ResourceServiceCache, func(res store.Resource) (bool, error) {
		c, err := decodeServiceCache(res)
		if err == nil {
			out[c.ServiceID] = c
		}
		return true, err
	})
	return out, err
}

// PurgeCache records a purge of service id's edge caches. Edges drop the
// matching entries as soon as their snapshot updates; a partitioned edge
// stops serving the service entirely once its policy TTL passes.
func (s *Service) PurgeCache(ctx context.Context, actor apiv1.Actor, id string, req apiv1.CachePurgeRequest) (apiv1.CachePurge, error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return apiv1.CachePurge{}, err
	}
	if err := req.Validate(); err != nil {
		return apiv1.CachePurge{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CachePurge{}, err
	}
	var p apiv1.CachePurge
	err = st.Update(ctx, func(tx *store.Tx) error {
		sv, err := loadService(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if !sv.Origin.IsProxy() || sv.Cache == nil {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "service has no edge cache (proxy origin with a cache policy)")
		}
		c, exists, err := loadServiceCache(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		c.Seq++
		p = apiv1.CachePurge{Schema: apiv1.SchemaCachePurge, ServiceID: id, Seq: c.Seq, Paths: slices.Clone(req.Paths),
			Prefixes: slices.Clone(req.Prefixes), All: req.All, CreatedAt: tx.Now().UTC(), Actor: actor}
		c.Purges = append(c.Purges, p)
		if n := len(c.Purges) - apiv1.MaxRetainedPurges; n > 0 {
			c.Floor = c.Purges[n-1].Seq
			c.Purges = slices.Delete(c.Purges, 0, n)
		}
		if p.All {
			// Everything before is purged: earlier purges are redundant.
			c.Floor, c.Purges = c.Seq-1, []apiv1.CachePurge{p}
		}
		rev := c.Revision
		c.Revision = 0
		ch := store.Change{Actor: actor, Summary: "edge cache purged", EventData: mustJSON(map[string]any{
			"service_id": id, "seq": p.Seq, "paths": len(p.Paths), "prefixes": len(p.Prefixes), "all": p.All, "customer_id": sv.CustomerID})}
		if exists {
			_, err = tx.Update(apiv1.ResourceServiceCache, id, rev, mustJSON(c), ch)
		} else {
			_, err = tx.Create(apiv1.ResourceServiceCache, id, mustJSON(c), ch)
		}
		return err
	})
	if err == nil {
		s.changed()
	}
	return p, err
}

// ServiceCache returns service id's purge state.
func (s *Service) ServiceCache(ctx context.Context, id string) (c apiv1.ServiceCache, err error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return c, err
	}
	st, err := s.store()
	if err != nil {
		return c, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadService(r, id); err != nil {
			return err
		}
		c, _, err = loadServiceCache(r, id)
		return err
	})
	return c, err
}

// CacheRoutes registers the purge API (card 26), scoped like services:
// customer-scoped users reach only services their customers own.
//
//	GET  /api/v1/services/{id}/purges   meridian.service_cache/v1
//	POST /api/v1/services/{id}/purges   meridian.cache_purge_request/v1 -> 202 meridian.cache_purge/v1
func (s *Service) CacheRoutes(mux *http.ServeMux, a *auth.Service) {
	// scoped loads the service and checks the caller's customer scope
	// (out of scope reads as not found).
	scoped := func(r *http.Request, perm auth.Permission) error {
		sv, err := s.GetService(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return a.CheckCustomer(r, perm, sv.CustomerID, apiv1.ResourceService, sv.ID)
	}
	mux.Handle("GET /api/v1/services/{id}/purges", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		if err := scoped(r, auth.PermServiceRead); err != nil {
			return err
		}
		c, err := s.ServiceCache(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, c)
		return nil
	})))
	mux.Handle("POST /api/v1/services/{id}/purges", a.Require(auth.PermServiceEdit, handler(func(w http.ResponseWriter, r *http.Request) error {
		if err := scoped(r, auth.PermServiceEdit); err != nil {
			return err
		}
		var req apiv1.CachePurgeRequest
		if err := readJSON(w, r, apiv1.SchemaCachePurgeRequest, &req); err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		res, err := s.PurgeCache(r.Context(), p.Actor(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusAccepted, res)
		return nil
	})))
}
