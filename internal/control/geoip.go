package control

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/geoip"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// IP geolocation database delivery (contracts v44 and v47). Snapshots of
// lookups of global zones and of edges with country rules name the
// controller's database by digest (readGeoIP); the node fetches the file once from GET /node/v1/geoip/{sha256} over
// its usual control transport (node- or controller-dialed) and verifies
// it. The file never travels inside a snapshot.

// readGeoIP reads the current database record (resource geoip/current);
// nil while none was downloaded.
func readGeoIP(r *store.ReadTx) (*apiv1.NodeGeoIP, error) {
	res, err := r.Get(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec apiv1.GeoIPRecord
	if json.Unmarshal(res.Data, &rec) != nil {
		return nil, nil // a bad record must not block snapshots
	}
	g := &apiv1.NodeGeoIP{SHA256: rec.SHA256, Size: rec.Size, Version: rec.Version}
	if g.Validate() != nil {
		return nil, nil
	}
	return g, nil
}

// readCountryRules collects the versions of services with country rules:
// those stored, those servers of later rollout stages or a rollback have,
// and drafts. A draft may still be wrong elsewhere; only its rules and its
// targets matter here.
func readCountryRules(r *store.ReadTx, stored []apiv1.Service, ro publish.Rollouts) ([]apiv1.Service, error) {
	var out []apiv1.Service
	add := func(sv *apiv1.Service) {
		if sv.Access.Countries() && sv.Access.Validate() == nil {
			out = append(out, *sv)
		}
	}
	for i := range stored {
		add(&stored[i])
		ro.Previous(stored[i], add)
	}
	err := listAll(r, apiv1.ResourceServiceDraft, func(res store.Resource) error {
		var d apiv1.ServiceDraft
		if json.Unmarshal(res.Data, &d) == nil && d.Spec.Access.Countries() {
			sv := d.Spec.Service(d.ServiceID, 1)
			add(&sv)
		}
		return nil // a bad record must not block snapshots
	})
	return out, err
}

// needsGeoIP reports whether node n with this snapshot needs the database: a
// lookup of a global zone, or an edge that has country rules or is selected
// by a service or draft with them (contract v47, section 10.3). The latter
// lets it load the database before it has to answer.
func needsGeoIP(cs *clusterState, n apiv1.NodeIdentity, snap *apiv1.ClusterSnapshot) bool {
	return geoip.Needed(snap) || slices.ContainsFunc(cs.countries, func(sv apiv1.Service) bool {
		member := slices.ContainsFunc(cs.members[n.ID], func(m apiv1.ShareMember) bool { return m.ShareID == sv.Origin.ShareID })
		return publish.Delivers(sv, n, member)
	})
}

// nodeGeoIPRoutes registers the database download on the node listener:
//
//	GET /node/v1/geoip/{sha256}   application/octet-stream (Range supported)
//
// A node gets only the file its current snapshot names.
func (s *Service) nodeGeoIPRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	mux.Handle("GET /node/v1/geoip/{sha256}", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		sum := r.PathValue("sha256")
		if !apiv1.ValidSHA256Hex(sum) {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "sha256 must be 64 lowercase hex digits"))
			return
		}
		s.mu.Lock()
		var want string
		if ns := s.nodes[n.ID]; ns != nil && ns.snap != nil && ns.snap.GeoIP != nil {
			want = ns.snap.GeoIP.SHA256
		}
		s.mu.Unlock()
		if want != sum {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodePermissionDenied, "this server's snapshot does not name that geolocation database"))
			return
		}
		path := ""
		if s.opts.GeoIPFile != nil {
			path = s.opts.GeoIPFile(sum)
		}
		f, err := os.Open(path)
		if path == "" || err != nil {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeNotFound, "the controller does not hold that geolocation database (any more)"))
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			httpapi.WriteError(w, apiv1.Wrap(apiv1.CodeInternal, err, "stat geolocation database"))
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"`+sum+`"`)
		http.ServeContent(w, r, "", st.ModTime(), f)
	})))
}
