package control

import (
	"context"
	"io"
	"net/http"
	"time"

	apiv1 "eridian/api/v1"
)

// Node side of share file operations (contract v45): the control response
// lists them; each runs once in the background: an upload pulls its bytes
// from the controller's node listener (over the same transport as the
// control stream, so controller-dialed nodes use the controller's
// connections) and hands them to ShareFileOps, which writes and verifies;
// the outcome is posted back.

// ShareFileHandler executes one share file operation. For uploads body
// streams exactly op.Size bytes and sha returns the controller's SHA-256
// (hex) once body hit EOF ("" if the stream broke); for deletes both are
// nil. It returns the outcome (ID and schema are filled in by the agent).
type ShareFileHandler func(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) apiv1.ShareFileOpResult

// ShareFileOpener opens the file of a read operation: exactly op.Size
// bytes, or an error when the file is not what op describes.
type ShareFileOpener func(ctx context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error)

// fileOpIdle aborts a content stream that delivers nothing for this long.
var fileOpIdle = time.Minute

var (
	// fileSendIdle and fileSendRate bound a file on its way to the
	// controller by what the connection takes, not by what the disk
	// gives. The connection's buffers empty at the caller's pace: up to
	// sendBuffers may still be on their way when the last byte was handed
	// over, and a full send buffer takes more only once about a third of
	// it (some 1.4 of 4 MiB) has drained. At the slowest rate the
	// controller allows a caller that is under three minutes. The
	// controller ends stalled downloads itself, sooner; this is for one
	// that no longer does.
	fileSendIdle       = 5 * time.Minute
	fileSendRate int64 = apiv1.MinShareDownloadRate
)

// sendBuffers is the most a connection is taken to hold in both kernels.
const sendBuffers = 16 << 20

// runShareFileOps starts the operations not seen before.
func (a *Agent) runShareFileOps(ctx context.Context, ops []apiv1.ShareFileOp) {
	if a.ShareFileOps == nil || len(ops) == 0 {
		return
	}
	a.mu.Lock()
	if a.fileOpsSeen == nil {
		a.fileOpsSeen = map[string]time.Time{}
	}
	now := a.now()
	for id, at := range a.fileOpsSeen {
		if now.Sub(at) > time.Hour {
			delete(a.fileOpsSeen, id)
		}
	}
	var start []apiv1.ShareFileOp
	for _, op := range ops {
		if _, ok := a.fileOpsSeen[op.ID]; ok {
			continue
		}
		a.fileOpsSeen[op.ID] = now
		start = append(start, op)
	}
	run := a.runCtx
	a.mu.Unlock()
	// The exchange's context ends with the exchange; operations run on
	// Run's (or, outside Run, detached from the exchange).
	if run == nil {
		run = context.WithoutCancel(ctx)
	}
	for _, op := range start {
		go a.runShareFileOp(run, op)
	}
}

func (a *Agent) runShareFileOp(ctx context.Context, op apiv1.ShareFileOp) {
	log := a.Logger.With("op", op.ID, "share", op.ShareID, "path", op.Path, "kind", op.Kind)
	var res apiv1.ShareFileOpResult
	switch op.Kind {
	case apiv1.ShareFileOpUpload:
		res = a.uploadShareFile(ctx, op)
	case apiv1.ShareFileOpRead:
		if res = a.sendShareFile(ctx, op); res.Code == "" {
			log.Info("share file sent", "size", op.Size)
			return // the content was the answer
		}
	default:
		res = a.ShareFileOps(ctx, op, nil, nil)
	}
	res.Schema, res.ID = apiv1.SchemaShareFileOpResult, op.ID
	res.Message = cleanText(res.Message)
	if len(res.Message) > 1024 {
		res.Message = res.Message[:1024]
	}
	if res.Code != "" {
		log.Warn("share file operation failed", "code", res.Code, "message", res.Message)
	} else {
		log.Info("share file operation done", "size", res.Size, "sha256", res.SHA256)
	}
	if err := a.post(ctx, apiv1.ShareFileOpResultPath(op.ID), res, nil, ""); err != nil {
		log.Warn("could not report the share file operation", "err", err)
	}
}

// sendShareFile streams the file of a read to the controller. A failure is
// posted as the result; the controller ignores it when the transfer had
// begun (it saw the stream break).
func (a *Agent) sendShareFile(ctx context.Context, op apiv1.ShareFileOp) apiv1.ShareFileOpResult {
	fail := func(err error) apiv1.ShareFileOpResult {
		code := apiv1.CodeOf(err)
		if !code.Known() {
			code = apiv1.CodeInternal
		}
		return apiv1.ShareFileOpResult{Code: code, Message: err.Error()}
	}
	if a.ShareFileRead == nil {
		return fail(apiv1.NewError(apiv1.CodeNotImplemented, "this agent does not send share files"))
	}
	f, err := a.ShareFileRead(ctx, op)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	u, err := a.nodeURL(apiv1.ShareFileOpContentPath(op.ID))
	if err != nil {
		return fail(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A controller that stops taking bytes ends the transfer.
	body := &sendReader{r: f, left: op.Size, cancel: cancel, idle: fileSendIdle,
		tail: fileSendIdle + time.Duration(min(op.Size, sendBuffers)*int64(time.Second)/fileSendRate)}
	body.t = time.AfterFunc(body.idle, cancel) // connecting
	defer body.t.Stop()
	req, err := http.NewRequestWithContext(rctx, http.MethodPut, u, io.NopCloser(body))
	if err != nil {
		return fail(err)
	}
	req.ContentLength = op.Size
	if op.Size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return fail(apiv1.Wrap(apiv1.CodeUnavailable, err, "send the file to the controller"))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return fail(apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d taking the file: %s", res.StatusCode, cleanText(string(b))))
	}
	return apiv1.ShareFileOpResult{}
}

// uploadShareFile fetches the content and runs the handler on it.
func (a *Agent) uploadShareFile(ctx context.Context, op apiv1.ShareFileOp) apiv1.ShareFileOpResult {
	fail := func(err error) apiv1.ShareFileOpResult {
		return apiv1.ShareFileOpResult{Code: apiv1.CodeOf(err), Message: err.Error()}
	}
	u, err := a.nodeURL(apiv1.ShareFileOpContentPath(op.ID))
	if err != nil {
		return fail(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u, nil)
	if err != nil {
		return fail(err)
	}
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return fail(apiv1.Wrap(apiv1.CodeUnavailable, err, "fetch upload from the controller"))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return fail(apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d fetching the upload: %s", res.StatusCode, cleanText(string(b))))
	}
	body := &idleReader{r: res.Body, cancel: cancel, idle: fileOpIdle}
	body.arm()
	defer body.stop()
	sha := func() string {
		if !body.eof {
			return ""
		}
		return res.Trailer.Get(apiv1.HeaderShareFileSHA256)
	}
	return a.ShareFileOps(ctx, op, body, sha)
}

// sendReader is a request body that cancels the request when the
// connection does not take the last piece within idle, or the controller
// does not answer within tail after all of it was taken. The transport
// asks for the next piece once the connection took the one before, so the
// clock runs between reads; time spent reading the disk does not count.
type sendReader struct {
	r          io.Reader
	left       int64
	cancel     context.CancelFunc
	idle, tail time.Duration
	t          *time.Timer
}

func (r *sendReader) Read(p []byte) (int, error) {
	r.t.Stop()
	n, err := r.r.Read(p)
	if r.left -= int64(n); r.left <= 0 || err != nil {
		r.t.Reset(r.tail)
	} else {
		r.t.Reset(r.idle)
	}
	return n, err
}

// idleReader cancels the request when no bytes arrive for idle.
type idleReader struct {
	r      io.Reader
	cancel context.CancelFunc
	idle   time.Duration
	t      *time.Timer
	eof    bool
}

func (r *idleReader) arm() { r.t = time.AfterFunc(r.idle, r.cancel) }
func (r *idleReader) stop() {
	if r.t != nil {
		r.t.Stop()
	}
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.t.Reset(r.idle)
	}
	if err == io.EOF {
		r.eof = true
	}
	return n, err
}
