package control

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// IP geolocation database delivery (contract v44). Snapshots of lookups
// of global zones name the controller's database by digest (readGeoIP);
// the lookup fetches the file once from GET /node/v1/geoip/{sha256} over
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

// needsGeoIP reports whether a node with this snapshot needs the database:
// a lookup of a global zone, or an edge with country rules (contract v47).
func needsGeoIP(snap *apiv1.ClusterSnapshot) bool {
	return slices.ContainsFunc(snap.Routes, func(r apiv1.NodeRoute) bool { return r.Scope == apiv1.ZoneScopeGlobal }) ||
		slices.ContainsFunc(snap.Services, func(sv apiv1.NodeService) bool { return sv.Access.Countries() })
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
