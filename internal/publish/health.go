package publish

import (
	"sync"
	"time"

	apiv1 "meridian/api/v1"
)

// Endpoint health (card 26). Every proxied request is a passive check:
// connection errors, timeouts and 5xx answers count as failures, anything
// else as success. unhealthy_threshold consecutive failures mark an
// endpoint down; healthy_threshold consecutive successes bring it back.
// With an active check path, Proxy.Run probes every endpoint each
// interval; without one, a down endpoint is retried by one request per
// interval (half-open), so it recovers once its origin does.

// EndpointStatus is one endpoint's health as seen by this edge.
type EndpointStatus struct {
	ServiceID string    `json:"service_id"`
	Endpoint  string    `json:"endpoint"`
	Healthy   bool      `json:"healthy"`
	Failures  int       `json:"consecutive_failures"`
	LastError string    `json:"last_error,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
}

type endpointHealth struct {
	down      bool
	fails     int
	oks       int
	lastErr   string
	checkedAt time.Time
	retryAt   time.Time // half-open retry (passive only)
	probing   bool
	nextProbe time.Time
}

type healthBook struct {
	mu sync.Mutex
	m  map[string]*endpointHealth
}

// endpointKey identifies an endpoint of a service; a changed URL or
// bucket starts with fresh health.
func endpointKey(svcID string, e apiv1.OriginEndpoint) string {
	return svcID + "\x00" + e.Name + "\x00" + e.URL + "\x00" + e.Bucket + "\x00" + e.KeyPrefix
}

func thresholds(hc *apiv1.OriginHealthCheck) (unhealthy, healthy int, interval time.Duration) {
	unhealthy, healthy, interval = apiv1.DefaultUnhealthyThreshold, apiv1.DefaultHealthyThreshold, apiv1.DefaultHealthInterval*time.Second
	if hc != nil {
		unhealthy, healthy, interval = hc.UnhealthyThreshold, hc.HealthyThreshold, time.Duration(hc.IntervalSeconds)*time.Second
	}
	return
}

func (b *healthBook) get(key string) *endpointHealth {
	if b.m == nil {
		b.m = map[string]*endpointHealth{}
	}
	h := b.m[key]
	if h == nil {
		h = &endpointHealth{}
		b.m[key] = h
	}
	return h
}

// order returns the endpoints to try: healthy (or due for a half-open
// retry) in configured order, then down ones as a last resort.
func (b *healthBook) order(svc *apiv1.NodeService, now time.Time) []apiv1.OriginEndpoint {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _, interval := thresholds(svc.HealthCheck)
	active := svc.HealthCheck != nil && svc.HealthCheck.Path != ""
	var up, down []apiv1.OriginEndpoint
	for _, e := range svc.Endpoints {
		h := b.get(endpointKey(svc.ServiceID, e))
		switch {
		case !h.down:
			up = append(up, e)
		case !active && !now.Before(h.retryAt):
			h.retryAt = now.Add(interval)
			up = append(up, e)
		default:
			down = append(down, e)
		}
	}
	return append(up, down...)
}

// record notes one check result for endpoint e of svc.
func (b *healthBook) record(svc *apiv1.NodeService, e apiv1.OriginEndpoint, ok bool, errMsg string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	unhealthy, healthy, interval := thresholds(svc.HealthCheck)
	h := b.get(endpointKey(svc.ServiceID, e))
	h.checkedAt = now
	if ok {
		h.fails, h.lastErr = 0, ""
		h.oks++
		if h.down && h.oks >= healthy {
			h.down = false
		}
		return
	}
	h.oks = 0
	h.fails++
	h.lastErr = errMsg
	if !h.down && h.fails >= unhealthy {
		h.down = true
		h.retryAt = now.Add(interval)
	}
}

// dueProbes marks and returns the endpoints of svc whose active probe is
// due (none without a check path).
func (b *healthBook) dueProbes(svc *apiv1.NodeService, now time.Time) []apiv1.OriginEndpoint {
	if svc.HealthCheck == nil || svc.HealthCheck.Path == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _, interval := thresholds(svc.HealthCheck)
	var out []apiv1.OriginEndpoint
	for _, e := range svc.Endpoints {
		h := b.get(endpointKey(svc.ServiceID, e))
		if h.probing || now.Before(h.nextProbe) {
			continue
		}
		h.probing, h.nextProbe = true, now.Add(interval)
		out = append(out, e)
	}
	return out
}

func (b *healthBook) probeDone(svc *apiv1.NodeService, e apiv1.OriginEndpoint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.get(endpointKey(svc.ServiceID, e)).probing = false
}

// status reports the endpoints of svc.
func (b *healthBook) status(svc *apiv1.NodeService) []EndpointStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]EndpointStatus, 0, len(svc.Endpoints))
	for _, e := range svc.Endpoints {
		h := b.get(endpointKey(svc.ServiceID, e))
		out = append(out, EndpointStatus{ServiceID: svc.ServiceID, Endpoint: e.Name, Healthy: !h.down, Failures: h.fails,
			LastError: h.lastErr, CheckedAt: h.checkedAt})
	}
	return out
}

// prune forgets endpoints not in keep.
func (b *healthBook) prune(keep map[string]bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.m {
		if !keep[k] {
			delete(b.m, k)
		}
	}
}
