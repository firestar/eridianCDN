package publish

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Reading access logs through the controller (contract section 12.4). The
// logs stay on the edges; every answer is read live from them.

// EdgeLogs reads the logs of edges (control.Service).
type EdgeLogs interface {
	// EdgeLogReady says why node cannot be asked: unavailable (offline) or
	// failed_precondition (a version without access logs).
	EdgeLogReady(node string) error
	EdgeLogList(ctx context.Context, node string, op apiv1.EdgeLogOp) (apiv1.AccessLogState, error)
	EdgeLogRead(ctx context.Context, node string, op apiv1.EdgeLogOp) (io.ReadCloser, int64, error)
}

// Bounds on log reads.
const (
	maxLogReads, maxUserLogReads = 8, 2
	maxLogLists, maxUserLogLists = 8, 2
	logListAtOnce                = 16
	// maxLogListed bounds the files in one list over all servers.
	maxLogListed = 20000
)

var (
	logListNode = 10 * time.Second // wait for one server
	logListAll  = 30 * time.Second
	logReadAll  = 15 * time.Minute // a whole download
	logReadIdle = time.Minute      // a caller that takes nothing
)

// logSlots counts what runs now, in all and per user.
type logSlots struct {
	what        string
	total, each int

	mu   sync.Mutex
	used int
	by   map[string]int
}

func (s *logSlots) take(who apiv1.Actor) (release func(), err error) {
	key := string(who.Kind) + "/" + who.ID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by[key] >= s.each || s.used >= s.total {
		return nil, apiv1.Errorf(apiv1.CodeResourceExhausted, "too many access log %s are running; wait for one to finish, then try again", s.what)
	}
	if s.by == nil {
		s.by = map[string]int{}
	}
	s.used++
	s.by[key]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used--
		if s.by[key]--; s.by[key] == 0 {
			delete(s.by, key)
		}
	}), nil
}

// logReader serves the access log routes.
type logReader struct {
	s            *Service
	a            *auth.Service
	edges        EdgeLogs
	lists, reads logSlots
}

// LogRoutes registers the access log API next to Routes:
//
//	GET /api/v1/services/{id}/access-log          eridian.access_log_list/v1; node_id (one server), limit (files per server)
//	GET /api/v1/services/{id}/access-log/content  node_id with file (a name from the list) or tail=1-1000
//
// Both need service_log.read. A customer-scoped user reaches the services
// of its customers, there only the servers the service is placed on, and
// only lines written while the service belonged to its present customer.
// A read is audited as service.access_log_read before the first byte is
// handed out. Too many at once: resource_exhausted (429).
func (s *Service) LogRoutes(mux *http.ServeMux, a *auth.Service, edges EdgeLogs) {
	l := &logReader{s: s, a: a, edges: edges,
		lists: logSlots{what: "lists", total: maxLogLists, each: maxUserLogLists}, reads: logSlots{what: "downloads", total: maxLogReads, each: maxUserLogReads}}
	mux.Handle("GET /api/v1/services/{id}/access-log", a.Require(auth.PermServiceLogRead, handler(l.list)))
	mux.Handle("GET /api/v1/services/{id}/access-log/content", a.Require(auth.PermServiceLogRead, handler(l.content)))
}

// service returns the service of r when the caller may read its logs, and
// the customer whose lines it may see ("": all).
func (l *logReader) service(r *http.Request) (apiv1.Service, string, error) {
	sv, err := l.s.GetService(r.Context(), r.PathValue("id"))
	if err != nil {
		return sv, "", err
	}
	if auth.ScopeFrom(r.Context()).All() {
		return sv, "", nil
	}
	if err := l.a.CheckCustomer(r, auth.PermServiceLogRead, sv.CustomerID, apiv1.ResourceService, sv.ID); err != nil {
		return sv, "", err
	}
	if sv.CustomerID == "" { // CheckCustomer refuses it already
		return sv, "", apiv1.NewError(apiv1.CodePermissionDenied, "this service belongs to no customer")
	}
	return sv, sv.CustomerID, nil
}

// servers are the edges sv is placed on. With node set it is that one, and
// for infrastructure users (all) also one that sv has left: its logs stay
// there for their retention time.
func (l *logReader) servers(ctx context.Context, sv *apiv1.Service, node string, all bool) (out []apiv1.NodeIdentity, err error) {
	if node != "" {
		if err := apiv1.ValidateID(node, apiv1.PrefixNode); err != nil {
			return nil, err.(*apiv1.Error).WithField("node_id")
		}
	}
	st, err := l.s.store()
	if err != nil {
		return nil, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		members, err := selectedMembers(r, *sv, nodes)
		if err != nil {
			return err
		}
		live := Live(nodes)
		out = placedEdges(sv, live, members)
		if node != "" {
			if all {
				out = slices.DeleteFunc(live, func(n apiv1.NodeIdentity) bool { return !slices.Contains(n.Roles, apiv1.RoleEdge) })
			}
			out = slices.DeleteFunc(out, func(n apiv1.NodeIdentity) bool { return n.ID != node })
		}
		return nil
	})
	if err == nil && node != "" && len(out) == 0 {
		err = apiv1.Errorf(apiv1.CodeNotFound, "server %s does not serve this service", node).WithField("node_id")
	}
	return out, err
}

func principal(r *http.Request) apiv1.Actor {
	p, _ := auth.PrincipalFrom(r.Context())
	return p.Actor()
}

func intParam(r *http.Request, name string, def, most int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > most {
		return 0, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s must be 1-%d", name, most).WithField(name)
	}
	return n, nil
}

func (l *logReader) list(w http.ResponseWriter, r *http.Request) error {
	sv, customer, err := l.service(r)
	if err != nil {
		return err
	}
	limit, err := intParam(r, "limit", apiv1.DefaultAccessLogFiles, apiv1.MaxAccessLogFiles)
	if err != nil {
		return err
	}
	nodes, err := l.servers(r.Context(), &sv, r.URL.Query().Get("node_id"), customer == "")
	if err != nil {
		return err
	}
	release, err := l.lists.take(principal(r))
	if err != nil {
		return err
	}
	defer release()
	op := apiv1.EdgeLogOp{ServiceID: sv.ID, CustomerID: customer, Limit: max(min(limit, maxLogListed/max(len(nodes), 1)), 1)}
	out := apiv1.AccessLogList{Schema: apiv1.SchemaAccessLogList, ServiceID: sv.ID, Enabled: sv.AccessLog != nil && sv.AccessLog.Enabled,
		Nodes: make([]apiv1.AccessLogNode, len(nodes))}
	ctx, cancel := context.WithTimeout(r.Context(), logListAll)
	defer cancel()
	slot := make(chan struct{}, logListAtOnce)
	var wg sync.WaitGroup
	for i, n := range nodes {
		out.Nodes[i] = apiv1.AccessLogNode{NodeID: n.ID, Name: n.Name}
		if err := l.edges.EdgeLogReady(n.ID); err != nil {
			out.Nodes[i].State, out.Nodes[i].Message = logNodeState(err)
			continue
		}
		slot <- struct{}{} // each holds it for logListNode at most
		wg.Go(func() {
			defer func() { <-slot }()
			nctx, cancel := context.WithTimeout(ctx, logListNode)
			defer cancel()
			st, err := l.edges.EdgeLogList(nctx, n.ID, op)
			if err != nil {
				out.Nodes[i].State, out.Nodes[i].Message = apiv1.AccessLogNodeError, "the server did not list its access logs: "+message(err)
				return
			}
			if customer != "" {
				st.Dropped = 0 // counts other customers' services too
			}
			out.Nodes[i].State, out.Nodes[i].Log = apiv1.AccessLogNodeOK, &st
		})
	}
	wg.Wait()
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, out)
	return nil
}

func message(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return "unknown error"
}

func logNodeState(err error) (apiv1.AccessLogNodeState, string) {
	if apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
		return apiv1.AccessLogNodeUnsupported, "this server runs a version without access logs; upgrade it"
	}
	return apiv1.AccessLogNodeOffline, "this server is offline; its access logs are on it and can be read when it is back"
}

func (l *logReader) content(w http.ResponseWriter, r *http.Request) error {
	sv, customer, err := l.service(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	op := apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, ServiceID: sv.ID, CustomerID: customer, File: q.Get("file")}
	if q.Has("file") == q.Has("tail") {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "give either file or tail").WithField("file")
	}
	if q.Has("tail") {
		op.Kind = apiv1.EdgeLogTail
		if op.Lines, err = intParam(r, "tail", 0, apiv1.MaxAccessLogTail); err != nil {
			return err
		}
		if op.Lines == 0 {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "tail must be 1-%d", apiv1.MaxAccessLogTail).WithField("tail")
		}
	} else if err := apiv1.ValidateAccessLogFile(op.File); err != nil {
		return err
	}
	if q.Get("node_id") == "" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "node_id is required").WithField("node_id")
	}
	nodes, err := l.servers(r.Context(), &sv, q.Get("node_id"), customer == "")
	if err != nil {
		return err
	}
	node := nodes[0]
	release, err := l.reads.take(principal(r))
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), logReadAll)
	defer cancel()
	body, size, err := l.edges.EdgeLogRead(ctx, node.ID, op)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := l.audit(ctx, principal(r), &sv, node.ID, op, size); err != nil {
		return err
	}
	name := op.File
	if name == "" {
		name = "tail.jsonl"
	}
	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson")
	if strings.HasSuffix(name, ".gz") {
		h.Set("Content-Type", "application/gzip")
	}
	// Lines hold what clients sent: never rendered or sniffed.
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": sv.ID + "_" + node.ID + "_" + name}))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set(apiv1.HeaderAccessLogNode, node.ID)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_, err = io.CopyBuffer(struct{ io.Writer }{deadlineWriter{w, rc}}, struct{ io.Reader }{body}, make([]byte, 64<<10))
	_ = rc.SetWriteDeadline(time.Time{})
	if err != nil {
		l.s.log.Warn("access log download failed", "service", sv.ID, "node_id", node.ID, "err", err)
		panic(http.ErrAbortHandler) // cut the answer: it must not look complete
	}
	return nil
}

// deadlineWriter ends a download whose caller takes nothing for logReadIdle.
type deadlineWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (d deadlineWriter) Write(p []byte) (int, error) {
	_ = d.rc.SetWriteDeadline(time.Now().Add(logReadIdle))
	return d.w.Write(p)
}

func (l *logReader) audit(ctx context.Context, actor apiv1.Actor, sv *apiv1.Service, node string, op apiv1.EdgeLogOp, size int64) error {
	st, err := l.s.store()
	if err != nil {
		return err
	}
	data := map[string]any{"name": sv.Name, "customer_id": sv.CustomerID, "node_id": node, "size": size}
	if op.Kind == apiv1.EdgeLogTail {
		data["tail"] = op.Lines
	} else {
		data["file"] = op.File
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Append(apiv1.Event{Type: "service.access_log_read", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: sv.ID}, Data: mustJSON(data)})
		return err
	})
}
