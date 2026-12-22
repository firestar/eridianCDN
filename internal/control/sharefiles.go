package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Share file uploads and deletes (contract v45), controller side. The
// controller never stores uploaded bytes: ShareFileOp registers the
// operation in memory, wakes the member's control poll (both reach modes:
// the poll runs over whichever connection carries the control stream), and
// the member pulls the content from the node listener, which copies the
// caller's request body straight through while hashing it. The member
// writes atomically, verifies size and SHA-256 and posts the outcome.

// Share file operation timing.
var (
	// fileOpClaimTimeout bounds how long a member may take to pick an
	// operation up (its poll is woken at once).
	fileOpClaimTimeout = 30 * time.Second
	// fileOpResultTimeout bounds the wait for the outcome once the content
	// was streamed (fsync of a large file) or a delete was claimed.
	fileOpResultTimeout = 5 * time.Minute
)

// fileOp is one pending operation.
type fileOp struct {
	op      apiv1.ShareFileOp
	node    string
	body    io.Reader
	claimed bool
	claimC  chan struct{} // closed on claim
	// copied gets the content stream's end (upload); room for two sends
	// (stream and an early member result) so no sender ever blocks.
	copied chan error
	result chan apiv1.ShareFileOpResult // the member's outcome
	sha    string                       // hex, set before copied gets nil
}

// fileOpTable holds the pending operations by ID.
type fileOpTable struct {
	mu   sync.Mutex
	byID map[string]*fileOp
}

func (t *fileOpTable) add(f *fileOp) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byID == nil {
		t.byID = map[string]*fileOp{}
	}
	t.byID[f.op.ID] = f
}

func (t *fileOpTable) remove(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byID, id)
}

// pending lists node's unclaimed operations (at most MaxShareFileOps).
func (t *fileOpTable) pending(node string) []apiv1.ShareFileOp {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []apiv1.ShareFileOp
	for _, f := range t.byID {
		if f.node == node && !f.claimed && len(out) < apiv1.MaxShareFileOps {
			out = append(out, f.op)
		}
	}
	return out
}

// claim marks node's operation id taken (once) and returns it.
func (t *fileOpTable) claim(node, id string, kind apiv1.ShareFileOpKind) (*fileOp, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.byID[id]
	if f == nil || f.node != node || f.op.Kind != kind {
		return nil, apiv1.Errorf(apiv1.CodeNotFound, "share file operation %s not found", id)
	}
	if f.claimed {
		return nil, apiv1.Errorf(apiv1.CodeAlreadyExists, "share file operation %s already taken", id)
	}
	f.claimed = true
	close(f.claimC)
	return f, nil
}

// lookup returns node's operation id.
func (t *fileOpTable) lookup(node, id string) *fileOp {
	t.mu.Lock()
	defer t.mu.Unlock()
	if f := t.byID[id]; f != nil && f.node == node {
		return f
	}
	return nil
}

// unclaimed removes id unless a member took it; it reports whether it did.
func (t *fileOpTable) dropUnclaimed(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.byID[id]
	if f == nil || f.claimed {
		return false
	}
	delete(t.byID, id)
	return true
}

// ShareFileOpReady reports whether node can take share file operations
// now: online over the control stream and advertising
// apiv1.CapabilityShareFiles. The error says why not.
func (s *Service) ShareFileOpReady(node string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[node]
	switch {
	case ns == nil || ns.conn != apiv1.ConnOnline:
		return apiv1.Errorf(apiv1.CodeUnavailable, "member %s is not online", node)
	case !ns.shareFiles:
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s runs an agent without share file uploads; upgrade it", node)
	}
	return nil
}

// ShareFileOp runs op (ID filled in here) on member node and returns its
// outcome. For uploads body supplies exactly op.Size bytes; it is read
// while the member pulls it, never buffered. A member error comes back as
// an *apiv1.Error with the member's code.
func (s *Service) ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error) {
	var zero apiv1.ShareFileOpResult
	op.ID = apiv1.NewID(apiv1.PrefixShareFileOp)
	if err := op.Validate(); err != nil {
		return zero, err
	}
	if err := s.ShareFileOpReady(node); err != nil {
		return zero, err
	}
	f := &fileOp{op: op, node: node, body: body, claimC: make(chan struct{}),
		copied: make(chan error, 2), result: make(chan apiv1.ShareFileOpResult, 1)}
	s.fops.add(f)
	defer s.fops.remove(op.ID)
	s.WakeNodes([]string{node})

	t := time.NewTimer(fileOpClaimTimeout)
	defer t.Stop()
	select {
	case <-f.claimC:
	case <-t.C:
		if s.fops.dropUnclaimed(op.ID) {
			return zero, apiv1.Errorf(apiv1.CodeUnavailable, "member %s did not pick the operation up within %s", node, fileOpClaimTimeout)
		}
		<-f.claimC
	case <-ctx.Done():
		if s.fops.dropUnclaimed(op.ID) {
			return zero, apiv1.Wrap(apiv1.CodeCanceled, ctx.Err(), "request canceled")
		}
		<-f.claimC
	}
	if op.Kind == apiv1.ShareFileOpUpload {
		select {
		case err := <-f.copied:
			if err != nil {
				return zero, err
			}
		case <-ctx.Done():
			return zero, apiv1.Wrap(apiv1.CodeCanceled, ctx.Err(), "request canceled")
		}
	}
	t.Reset(fileOpResultTimeout)
	select {
	case res := <-f.result:
		if res.Code != "" {
			return res, apiv1.Errorf(res.Code, "member %s: %s", node, res.Message)
		}
		if op.Kind == apiv1.ShareFileOpUpload && (res.Size != op.Size || res.SHA256 != f.sha) {
			return res, apiv1.Errorf(apiv1.CodeInternal, "member %s stored %d bytes sha256 %s, sent %d bytes sha256 %s",
				node, res.Size, res.SHA256, op.Size, f.sha)
		}
		return res, nil
	case <-t.C:
		return zero, apiv1.Errorf(apiv1.CodeDeadlineExceeded, "member %s did not report the outcome within %s", node, fileOpResultTimeout)
	case <-ctx.Done():
		return zero, apiv1.Wrap(apiv1.CodeCanceled, ctx.Err(), "request canceled")
	}
}

// errShortBody: the caller's body ended before op.Size bytes.
var errShortBody = apiv1.NewError(apiv1.CodeInvalidArgument, "request body ended before Content-Length bytes")

// nodeShareFileRoutes registers the member side of share file operations
// on the node listener (both reach modes; RequireNode per request):
//
//	GET  /node/v1/share-file-ops/{id}/content   upload bytes, trailer X-Eridian-Sha256
//	POST /node/v1/share-file-ops/{id}/result    eridian.share_file_op_result/v1 -> 204
func (s *Service) nodeShareFileRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	node := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
		}
		return n.ID, ok
	}
	mux.Handle("GET /node/v1/share-file-ops/{id}/content", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := node(w, r)
		if !ok {
			return
		}
		f, err := s.fops.claim(id, r.PathValue("id"), apiv1.ShareFileOpUpload)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		h := sha256.New()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Trailer", apiv1.HeaderShareFileSHA256)
		w.WriteHeader(http.StatusOK)
		// Send the headers now: a stream cut later must reach the member
		// as a broken body, never as a lost response its client retries.
		_ = http.NewResponseController(w).Flush()
		n, err := io.Copy(w, io.TeeReader(io.LimitReader(f.body, f.op.Size), h))
		if err == nil && n != f.op.Size {
			err = errShortBody
		}
		if err != nil {
			// Which side failed: a failed read of the caller's body is
			// the caller's error; a failed write is the member's link.
			var ae *apiv1.Error
			if !errors.As(err, &ae) {
				ae = apiv1.Wrap(apiv1.CodeUnavailable, err, "streaming the upload to the member failed")
			}
			f.copied <- ae
			// Cut the stream: the member must see a broken transfer, never
			// a clean end of a short file.
			panic(http.ErrAbortHandler)
		}
		f.sha = hex.EncodeToString(h.Sum(nil))
		w.Header().Set(apiv1.HeaderShareFileSHA256, f.sha)
		f.copied <- nil
	})))
	mux.Handle("POST /node/v1/share-file-ops/{id}/result", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := node(w, r)
		if !ok {
			return
		}
		var res apiv1.ShareFileOpResult
		if err := readJSON(w, r, apiv1.SchemaShareFileOpResult, &res); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if res.ID != r.PathValue("id") {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "result id does not match the path").WithField("id"))
			return
		}
		f := s.fops.lookup(id, res.ID)
		if f == nil {
			httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeNotFound, "share file operation %s not found", res.ID))
			return
		}
		// A delete (or an upload the member refused before fetching) is
		// claimed by its result.
		if f.op.Kind == apiv1.ShareFileOpDelete || res.Code != "" {
			_, _ = s.fops.claim(id, res.ID, f.op.Kind)
			if f.op.Kind == apiv1.ShareFileOpUpload {
				select {
				case f.copied <- nil: // nothing will be streamed
				default:
				}
			}
		}
		select {
		case f.result <- res:
		default: // a second result is ignored
		}
		w.WriteHeader(http.StatusNoContent)
	})))
}
