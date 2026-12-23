package control

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Reading access logs of edges (contract v47, section 12.4), controller
// side. It follows the share file operations (sharefiles.go): an operation
// is registered in memory and wakes the edge's control poll, which runs
// over whichever connection carries the control stream; the edge posts a
// result (list) or PUTs the bytes (read, tail), which go straight on to the
// caller. The controller stores nothing. Operations go only to edges that
// report apiv1.FeatureAccessLog.

// logOp is one pending operation.
type logOp struct {
	op      apiv1.EdgeLogOp
	node    string
	claimed bool
	result  chan apiv1.EdgeLogOpResult // room for one
	// size gets the length of a read or tail once the edge starts sending;
	// its bytes go into sink.
	size chan int64
	sink *io.PipeWriter
}

// logOpTable holds the pending operations by ID.
type logOpTable struct {
	mu   sync.Mutex
	byID map[string]*logOp
}

func (t *logOpTable) add(o *logOp) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byID == nil {
		t.byID = map[string]*logOp{}
	}
	t.byID[o.op.ID] = o
}

func (t *logOpTable) remove(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byID, id)
}

// pending lists node's operations that it has not taken yet.
func (t *logOpTable) pending(node string) []apiv1.EdgeLogOp {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []apiv1.EdgeLogOp
	for _, o := range t.byID {
		if o.node == node && !o.claimed && len(out) < apiv1.MaxEdgeLogOps {
			out = append(out, o.op)
		}
	}
	return out
}

// claim marks node's operation id taken, once. content says whether its
// bytes or a result arrive; a result may also refuse a read.
func (t *logOpTable) claim(node, id string, content bool) (*logOp, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	o := t.byID[id]
	if o == nil || o.node != node || (content && o.op.Kind == apiv1.EdgeLogList) {
		return nil, apiv1.Errorf(apiv1.CodeNotFound, "log operation %s not found", id)
	}
	if o.claimed {
		return nil, apiv1.Errorf(apiv1.CodeAlreadyExists, "log operation %s already taken", id)
	}
	o.claimed = true
	return o, nil
}

// EdgeLogReady reports whether node's access logs can be read now. The
// error says why not: unavailable (offline) or failed_precondition (a
// version without access logs).
func (s *Service) EdgeLogReady(node string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[node]
	switch {
	case ns != nil && ns.edge != nil && !ns.edge.Has(apiv1.FeatureAccessLog):
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s runs a version without access logs; upgrade it", node)
	case ns == nil || ns.conn != apiv1.ConnOnline || ns.edge == nil:
		return apiv1.Errorf(apiv1.CodeUnavailable, "server %s is offline; its access logs are on it and can be read when it is back", node)
	}
	return nil
}

// startLogOp registers op (ID filled in here) and wakes node.
func (s *Service) startLogOp(node string, op apiv1.EdgeLogOp, sink *io.PipeWriter) (*logOp, error) {
	op.ID = apiv1.NewID(apiv1.PrefixEdgeLogOp)
	if err := op.Validate(); err != nil {
		return nil, err
	}
	if err := s.EdgeLogReady(node); err != nil {
		return nil, err
	}
	o := &logOp{op: op, node: node, result: make(chan apiv1.EdgeLogOpResult, 1), size: make(chan int64, 1), sink: sink}
	s.lops.add(o)
	s.WakeNodes([]string{node})
	return o, nil
}

// EdgeLogList asks node for its log files (op of kind list). ctx bounds the
// wait.
func (s *Service) EdgeLogList(ctx context.Context, node string, op apiv1.EdgeLogOp) (apiv1.AccessLogState, error) {
	op.Kind = apiv1.EdgeLogList
	o, err := s.startLogOp(node, op, nil)
	if err != nil {
		return apiv1.AccessLogState{}, err
	}
	defer s.lops.remove(o.op.ID)
	t := time.NewTimer(fileOpClaimTimeout)
	defer t.Stop()
	select {
	case res := <-o.result:
		switch {
		case res.Code != "":
			return apiv1.AccessLogState{}, apiv1.Errorf(res.Code, "server %s: %s", node, res.Message)
		case res.State == nil:
			return apiv1.AccessLogState{}, apiv1.Errorf(apiv1.CodeInternal, "server %s answered without a list", node)
		}
		return *res.State, nil
	case <-t.C:
	case <-ctx.Done():
	}
	return apiv1.AccessLogState{}, apiv1.Errorf(apiv1.CodeUnavailable, "server %s did not answer in time", node)
}

// EdgeLogRead asks node for the bytes of op (kind read or tail) and returns
// them as they arrive, with their number. The edge is read only as fast as
// the caller reads, and the reader fails unless exactly that many bytes
// arrive. Close the reader; it also ends with ctx.
func (s *Service) EdgeLogRead(ctx context.Context, node string, op apiv1.EdgeLogOp) (io.ReadCloser, int64, error) {
	if op.Kind != apiv1.EdgeLogRead && op.Kind != apiv1.EdgeLogTail {
		return nil, 0, apiv1.NewError(apiv1.CodeInternal, "lists go through EdgeLogList")
	}
	pr, pw := io.Pipe()
	o, err := s.startLogOp(node, op, pw)
	if err != nil {
		return nil, 0, err
	}
	r := &fileOpReader{PipeReader: pr, done: func() { s.lops.remove(o.op.ID) }}
	r.stop = context.AfterFunc(ctx, func() { pr.CloseWithError(apiv1.Wrap(apiv1.CodeCanceled, ctx.Err(), "request canceled")) })
	t := time.NewTimer(fileOpClaimTimeout)
	defer t.Stop()
	select {
	case n := <-o.size:
		return r, n, nil
	case res := <-o.result:
		if res.Code == "" {
			res.Code, res.Message = apiv1.CodeInternal, "answered without sending the log"
		}
		err = apiv1.Errorf(res.Code, "server %s: %s", node, res.Message)
	case <-t.C:
		err = apiv1.Errorf(apiv1.CodeUnavailable, "server %s did not start sending within %s", node, fileOpClaimTimeout)
	case <-ctx.Done():
		err = apiv1.Wrap(apiv1.CodeCanceled, ctx.Err(), "request canceled")
	}
	r.Close() // an edge that starts later fails
	return nil, 0, err
}

// nodeEdgeLogRoutes registers the edge side of log operations on the node
// listener (both reach modes; RequireNode per request):
//
//	PUT  /node/v1/edge-log-ops/{id}/content   the bytes of a read or tail (Content-Length) -> 204
//	POST /node/v1/edge-log-ops/{id}/result    eridian.edge_log_op_result/v1 -> 204
func (s *Service) nodeEdgeLogRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	handle := func(f func(w http.ResponseWriter, r *http.Request, node string) error) http.Handler {
		return na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			n, ok := from(r.Context())
			err := error(apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			if ok {
				err = f(w, r, n.ID)
			}
			if err != nil {
				w.Header().Set("Connection", "close") // the body may not have been read
				httpapi.WriteError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	}
	mux.Handle("PUT /node/v1/edge-log-ops/{id}/content", handle(func(w http.ResponseWriter, r *http.Request, node string) error {
		size := r.ContentLength
		if size < 0 || size > apiv1.MaxEdgeLogReadBytes {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "Content-Length must be 0-%d", apiv1.MaxEdgeLogReadBytes)
		}
		o, err := s.lops.claim(node, r.PathValue("id"), true)
		if err != nil {
			return err
		}
		o.size <- size
		rc := http.NewResponseController(w)
		n, err := io.Copy(o.sink, io.LimitReader(stallReader{r.Body, rc}, size))
		_ = rc.SetReadDeadline(time.Time{})
		if err != nil || n != size {
			o.sink.CloseWithError(apiv1.Errorf(apiv1.CodeUnavailable, "server %s stopped sending after %d of %d bytes", node, n, size))
			return apiv1.NewError(apiv1.CodeCanceled, "the download ended early")
		}
		o.sink.Close()
		return nil
	}))
	mux.Handle("POST /node/v1/edge-log-ops/{id}/result", handle(func(w http.ResponseWriter, r *http.Request, node string) error {
		var res apiv1.EdgeLogOpResult
		if err := readJSONLimit(w, r, apiv1.MaxEdgeLogOpResultBytes, apiv1.SchemaEdgeLogOpResult, &res); err != nil {
			return err
		}
		if res.ID != r.PathValue("id") {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "result id does not match the path").WithField("id")
		}
		o, err := s.lops.claim(node, res.ID, false)
		if err != nil {
			return err
		}
		o.result <- res // claimed once, so there is room
		return nil
	}))
}

// ---- dropped lines ----

// Alerts is the ops inbox (ops.Service).
type Alerts interface {
	RaiseAlert(ctx context.Context, a apiv1.Alert) error
	ResolveAlert(ctx context.Context, key, reason string) error
}

const (
	// dropAlertEvery touches an open alert at most this often while lines
	// are still dropped, and dropAlertQuiet without new drops resolves it.
	dropAlertEvery = 5 * time.Minute
	dropAlertQuiet = 30 * time.Minute
)

// dropWatch follows the dropped lines of one edge.
type dropWatch struct {
	seen         uint64
	last, raised time.Time // last increase; last time the alert was raised
	open         bool
	pending      uint64 // dropped since raised
}

// next takes the reported count at now and says whether to raise or
// resolve the edge's alert. The count starts again with the agent.
func (w *dropWatch) next(count uint64, now time.Time) (raise uint64, resolve bool) {
	switch {
	case count > w.seen:
		w.pending += count - w.seen
	case count < w.seen:
		w.pending += count
	}
	if count != w.seen && count > 0 {
		w.last = now
	}
	w.seen = count
	switch {
	case w.pending > 0 && (!w.open || now.Sub(w.raised) >= dropAlertEvery):
		raise, w.pending, w.open, w.raised = w.pending, 0, true, now
	case w.open && now.Sub(w.last) >= dropAlertQuiet:
		w.open, resolve = false, true
	}
	return raise, resolve
}

// SetAlerts sets the ops inbox for dropped log lines (it is built after
// this service).
func (s *Service) SetAlerts(a Alerts) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alerts = a
}

// checkLogDrops raises an alert for every edge that drops access log lines
// and resolves it once it has not for a while. Only Run calls it.
func (s *Service) checkLogDrops(ctx context.Context) {
	type todo struct {
		id, name string
		raise    uint64
	}
	var todos []todo
	now := s.now()
	s.mu.Lock()
	alerts := s.alerts
	for id, ns := range s.nodes {
		if alerts == nil || ns.edge == nil || (ns.edge.LogDropped == 0 && s.drops[id] == nil) {
			continue
		}
		w := s.drops[id]
		if w == nil {
			if s.drops == nil {
				s.drops = map[string]*dropWatch{}
			}
			w = &dropWatch{}
			if now.Sub(s.started) < time.Minute {
				// Counted before this controller started; an alert from
				// then may still be open.
				w = &dropWatch{seen: ns.edge.LogDropped, last: now, open: true, raised: now}
			}
			s.drops[id] = w
		}
		if raise, resolve := w.next(ns.edge.LogDropped, now); raise > 0 || resolve {
			name := id
			if ns.snap != nil && ns.snap.Node.Name != "" {
				name = ns.snap.Node.Name
			}
			todos = append(todos, todo{id, name, raise})
		}
	}
	s.mu.Unlock()
	for _, t := range todos {
		key := apiv1.AlertAccessLogDropped + ":" + t.id
		var err error
		if t.raise > 0 {
			err = alerts.RaiseAlert(ctx, apiv1.Alert{Key: key, Source: apiv1.AlertSourceAccessLog, Condition: apiv1.AlertAccessLogDropped,
				Severity: apiv1.AlertWarning, Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: t.id},
				Message: fmt.Sprintf("Server %s could not write %s access log lines (disk full or too slow, or a size limit). Requests are not affected.",
					t.name, strconv.FormatUint(t.raise, 10))})
		} else {
			err = alerts.ResolveAlert(ctx, key, "no access log lines dropped for 30 minutes")
		}
		if err != nil && ctx.Err() == nil {
			s.log.Warn("could not update the access log alert", "node_id", t.id, "err", err)
		}
	}
}
