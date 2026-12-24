package publish

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
)

// usageCounter meters one service on this edge (card 19).
type usageCounter struct {
	requests atomic.Uint64
	bytes    atomic.Uint64
}

func (e *Edge) counter(id string) *usageCounter {
	e.umu.Lock()
	defer e.umu.Unlock()
	if e.usage == nil {
		e.usage = map[string]*usageCounter{}
	}
	c := e.usage[id]
	if c == nil {
		c = &usageCounter{}
		e.usage[id] = c
	}
	return c
}

// Usage returns the cumulative requests and response body bytes served
// per service since this process started, in service ID order (sent in
// heartbeats; the controller meters customers from the differences).
// Only requests that passed every delivery gate and were not refused by
// access rules, rate limit or signature check are counted.
func (e *Edge) Usage() []apiv1.ServiceUsage {
	e.umu.Lock()
	out := make([]apiv1.ServiceUsage, 0, len(e.usage))
	for id, c := range e.usage {
		out = append(out, apiv1.ServiceUsage{ServiceID: id, Requests: c.requests.Load(), Bytes: c.bytes.Load()})
	}
	e.umu.Unlock()
	slices.SortFunc(out, func(a, b apiv1.ServiceUsage) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	if len(out) > apiv1.MaxUsageReports {
		out = out[:apiv1.MaxUsageReports]
	}
	return out
}

// countingWriter counts response body bytes and remembers the status.
// ReadFrom keeps the underlying writer's sendfile path.
type countingWriter struct {
	http.ResponseWriter
	n      *atomic.Uint64
	status int
}

func (w *countingWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.n.Add(uint64(n))
	return n, err
}

func (w *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	var (
		n   int64
		err error
	)
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		n, err = io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
	}
	if n > 0 {
		w.n.Add(uint64(n))
	}
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// latencySlots is the edge latency histogram's size: one slot per
// apiv1.LatencyBoundsMs bound plus overflow.
const latencySlots = 14

func init() {
	if len(apiv1.LatencyBoundsMs)+1 != latencySlots {
		panic("publish: latencySlots does not match apiv1.LatencyBoundsMs")
	}
}

// served records one finished request's duration and 5xx status.
func (e *Edge) served(w *countingWriter, start time.Time) {
	d := max(time.Since(start), 0)
	e.latencyMicros.Add(uint64(d / time.Microsecond))
	e.latencyHist[apiv1.LatencyBucketIndex(float64(d)/float64(time.Millisecond))].Add(1)
	if w.status >= 500 {
		e.errors.Add(1)
	}
}

// Telemetry returns the edge's cumulative request counters since process
// start (card 35) and, with a proxy, its cache counters.
func (e *Edge) Telemetry() (apiv1.EdgeCounters, *apiv1.CacheCounters) {
	var ec apiv1.EdgeCounters
	e.umu.Lock()
	for _, c := range e.usage {
		ec.Requests += c.requests.Load()
		ec.Bytes += c.bytes.Load()
	}
	e.umu.Unlock()
	ec.Errors, ec.LatencyMicros = e.errors.Load(), e.latencyMicros.Load()
	ec.LatencyBuckets = make([]uint64, latencySlots)
	for i := range e.latencyHist {
		ec.LatencyBuckets[i] = e.latencyHist[i].Load()
	}
	if e.Proxy == nil {
		return ec, nil
	}
	cc := e.Proxy.CacheCounters()
	return ec, &cc
}
