package control

import (
	"context"
	"net"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// listenProbeTimeout bounds one listen probe dial (ST5 follow-up).
const listenProbeTimeout = 3 * time.Second

// maxProbeDone bounds the remembered probe outcomes.
const maxProbeDone = 64

// runListenProbes dials the addresses of the listen probe requests not
// answered yet (in parallel, bounded) and queues the outcomes for the next
// heartbeat. A request answered before is answered again from memory. It
// reports whether any outcome was queued.
func (a *Agent) runListenProbes(ctx context.Context, reqs []apiv1.ListenProbeRequest) bool {
	if len(reqs) == 0 {
		return false
	}
	dial := a.DialProbe
	if dial == nil {
		dial = func(ctx context.Context, addr string) error {
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return c.Close()
		}
	}
	a.mu.Lock()
	if a.probeDone == nil {
		a.probeDone = map[string]apiv1.ListenProbeResult{}
	}
	var todo []apiv1.ListenProbeRequest
	var out []apiv1.ListenProbeResult
	for _, r := range reqs {
		if res, ok := a.probeDone[r.ID]; ok {
			out = append(out, res)
		} else {
			todo = append(todo, r)
		}
	}
	a.mu.Unlock()
	res := make([]apiv1.ListenProbeResult, len(todo))
	var wg sync.WaitGroup
	for i, r := range todo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, listenProbeTimeout)
			defer cancel()
			out := apiv1.ListenProbeResult{ID: r.ID, OK: true, Message: "connected to " + r.Addr}
			if err := dial(pctx, r.Addr); err != nil {
				out = apiv1.ListenProbeResult{ID: r.ID, Message: cleanText("cannot connect to " + r.Addr + ": " + err.Error())}
			}
			out.At = a.now().UTC()
			res[i] = out
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return false // cancelled: the next response asks again
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.probeDone)+len(res) > maxProbeDone {
		a.probeDone = map[string]apiv1.ListenProbeResult{}
	}
	for _, r := range res {
		a.probeDone[r.ID] = r
	}
	out = append(out, res...)
	if len(out) > apiv1.MaxListenProbes {
		out = out[:apiv1.MaxListenProbes]
	}
	a.probeResults = out
	if len(res) > 0 {
		a.Logger.Info("listen probes answered", "count", len(res))
	}
	return len(res) > 0
}
