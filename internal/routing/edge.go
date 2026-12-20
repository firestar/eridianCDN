package routing

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/inventory"
	"eridian/internal/transfer"
)

// Snapshots is the node's applied cluster state (control.Agent).
type Snapshots interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
}

// EdgeLoad is the edge's live state (publish.Edge).
type EdgeLoad interface {
	InFlight() int64
	BytesServed() uint64
	ServiceStatus(serviceID string) (bool, string)
}

// DefaultCapacity is the outbound capacity an edge reports when
// edge.capacity_bytes_per_second is unset (1 Gbit/s).
const DefaultCapacity = 125_000_000

// EdgeServer answers this edge's lookups on the agent peer listener
// (mutual TLS, node certificates):
//
//	GET /peer/v1/routing/status                      eridian.edge_status/v1
//	GET /peer/v1/routing/shares/{share}/inventory?base=N  eridian.inventory/v1 (304 when current)
//
// Only lookups listed in a delivered service's lookup_node_ids are
// answered, and only about those services and their origin shares. The
// inventory is the edge's replica index: which files it holds.
type EdgeServer struct {
	Creds     transfer.Credentials
	Snapshots Snapshots
	Inventory transfer.IndexSource
	// Load is the edge's content server; nil: the process has no edge
	// role, every service is reported as not served.
	Load     EdgeLoad
	Capacity int64 // bytes/s; 0 = DefaultCapacity
	Now      func() time.Time
	Log      *slog.Logger

	mu      sync.Mutex
	samples []rateSample
	// liveCapacity overrides Capacity when > 0 (SetCapacity).
	liveCapacity atomic.Int64
}

// SetCapacity overrides the reported capacity live (card ST3
// edge.capacity_bytes_per_second); 0 goes back to Capacity.
func (s *EdgeServer) SetCapacity(bytesPerSecond int64) { s.liveCapacity.Store(bytesPerSecond) }

type rateSample struct {
	at    time.Time
	bytes uint64
}

func (s *EdgeServer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Routes registers the endpoints on mux.
func (s *EdgeServer) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /peer/v1/routing/status", s.handleStatus)
	mux.HandleFunc("GET /peer/v1/routing/shares/{share}/inventory", s.handleInventory)
}

// authorize returns the calling lookup's node ID and the services in this
// node's snapshot that list it.
func (s *EdgeServer) authorize(r *http.Request) (string, string, []apiv1.NodeService, error) {
	_, ca, self, ok := s.Creds.PeerCredentials()
	if !ok {
		return "", "", nil, apiv1.NewError(apiv1.CodeUnavailable, "node is not enrolled")
	}
	if r.TLS == nil {
		return "", "", nil, apiv1.NewError(apiv1.CodeUnauthenticated, "peer certificate required")
	}
	peer, err := transfer.VerifyPeer(r.TLS.PeerCertificates, ca, "", s.now())
	if err != nil {
		return "", "", nil, apiv1.Wrap(apiv1.CodeUnauthenticated, err, "peer certificate required")
	}
	snap, ok := s.Snapshots.Snapshot()
	if !ok {
		return "", "", nil, apiv1.NewError(apiv1.CodeUnavailable, "no cluster snapshot yet")
	}
	var svcs []apiv1.NodeService
	for _, sv := range snap.Services {
		if slices.Contains(sv.LookupNodeIDs, peer) {
			svcs = append(svcs, sv)
		}
	}
	if len(svcs) == 0 {
		return "", "", nil, apiv1.Errorf(apiv1.CodePermissionDenied, "node %s is not a lookup of any service on this edge", peer)
	}
	return peer, self, svcs, nil
}

func (s *EdgeServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, self, svcs, err := s.authorize(r)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	now := s.now().UTC()
	capacity := s.Capacity
	if c := s.liveCapacity.Load(); c > 0 {
		capacity = c // node setting edge.capacity_bytes_per_second (card ST3)
	}
	st := apiv1.EdgeStatus{Schema: apiv1.SchemaEdgeStatus, NodeID: self, Time: now, CapacityBytesPerSecond: capacity,
		Services: make([]apiv1.EdgeServiceStatus, 0, len(svcs))}
	if st.CapacityBytesPerSecond <= 0 {
		st.CapacityBytesPerSecond = DefaultCapacity
	}
	if s.Load != nil {
		st.InFlight = max(s.Load.InFlight(), 0)
		st.BytesPerSecond = s.rate(now, s.Load.BytesServed())
	}
	for _, sv := range svcs {
		ok, reason := false, "this node has no edge role"
		if s.Load != nil {
			ok, reason = s.Load.ServiceStatus(sv.ServiceID)
		}
		if ok {
			reason = ""
		}
		st.Services = append(st.Services, apiv1.EdgeServiceStatus{ServiceID: sv.ServiceID, Serving: ok, Reason: reason})
	}
	httpapi.WriteJSON(w, http.StatusOK, st)
}

// rate is the outbound byte rate over the last ~30s of samples. A sample
// is kept at most every second, whoever asks.
func (s *EdgeServer) rate(now time.Time, total uint64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.samples); n == 0 || now.Sub(s.samples[n-1].at) >= time.Second {
		s.samples = append(s.samples, rateSample{now, total})
	}
	for len(s.samples) > 2 && now.Sub(s.samples[1].at) >= 30*time.Second {
		s.samples = s.samples[1:]
	}
	first := s.samples[0]
	dt := now.Sub(first.at).Seconds()
	if dt < 1 || total < first.bytes {
		return 0
	}
	return int64(float64(total-first.bytes) / dt)
}

func (s *EdgeServer) handleInventory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, self, svcs, err := s.authorize(r)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	share := r.PathValue("share")
	if err := apiv1.ValidateID(share, apiv1.PrefixShare); err != nil {
		httpapi.WriteError(w, err)
		return
	}
	if !slices.ContainsFunc(svcs, func(sv apiv1.NodeService) bool { return sv.ShareID == share }) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodePermissionDenied, "share %s is not published to the caller's routes", share))
		return
	}
	var base uint64
	if v := r.URL.Query().Get("base"); v != "" {
		if base, err = strconv.ParseUint(v, 10, 64); err != nil {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "base must be a generation number").WithField("base"))
			return
		}
	}
	ix := s.Inventory.Index()
	if ix == nil {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnavailable, "inventory is not open"))
		return
	}
	ss, err := ix.Share(r.Context(), share)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	if ss.Root == "" {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeUnavailable, "share %s is not indexed", share))
		return
	}
	sw := &startWriter{w: w}
	err = ix.WriteInventoryWith(r.Context(), sw, self, share, base, false)
	switch {
	case err == nil:
	case errors.Is(err, inventory.ErrUpToDate) && !sw.started:
		w.WriteHeader(http.StatusNotModified)
	case !sw.started:
		httpapi.WriteError(w, err)
	default:
		panic(http.ErrAbortHandler) // truncated document: the lookup discards it
	}
}

// startWriter sets the success headers on first write, so an export that
// fails before producing output can still answer with an error.
type startWriter struct {
	w       http.ResponseWriter
	started bool
}

func (sw *startWriter) Write(p []byte) (int, error) {
	if !sw.started {
		sw.started = true
		sw.w.Header().Set("Content-Type", "application/json; charset=utf-8")
		sw.w.WriteHeader(http.StatusOK)
	}
	return sw.w.Write(p)
}
