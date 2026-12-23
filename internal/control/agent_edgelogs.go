package control

import (
	"context"
	"io"
	"net/http"
	"time"

	apiv1 "eridian/api/v1"
)

// Edge side of access log operations (contract v47): the control response
// lists them, each runs once in the background and is answered over the
// same transport as the control stream.

// EdgeLogHandler reads the edge's own access logs (publish.AccessLogs).
type EdgeLogHandler interface {
	// EdgeLogList answers a list operation.
	EdgeLogList(op apiv1.EdgeLogOp) apiv1.AccessLogState
	// EdgeLogOpen opens the bytes of a read or tail operation and says how
	// many they are.
	EdgeLogOpen(ctx context.Context, op apiv1.EdgeLogOp) (io.ReadCloser, int64, error)
}

// runEdgeLogOps starts the operations not seen before.
func (a *Agent) runEdgeLogOps(ctx context.Context, ops []apiv1.EdgeLogOp) {
	if a.EdgeLogs == nil || len(ops) == 0 {
		return
	}
	a.mu.Lock()
	now := a.now()
	if a.logOpsSeen == nil {
		a.logOpsSeen = map[string]time.Time{}
	}
	for id, at := range a.logOpsSeen {
		if now.Sub(at) > time.Hour {
			delete(a.logOpsSeen, id)
		}
	}
	var start []apiv1.EdgeLogOp
	for _, op := range ops {
		if _, ok := a.logOpsSeen[op.ID]; !ok {
			a.logOpsSeen[op.ID] = now
			start = append(start, op)
		}
	}
	run := a.runCtx // the exchange's context ends with the exchange
	a.mu.Unlock()
	if run == nil {
		run = context.WithoutCancel(ctx)
	}
	for _, op := range start {
		go a.runEdgeLogOp(run, op)
	}
}

func (a *Agent) runEdgeLogOp(ctx context.Context, op apiv1.EdgeLogOp) {
	log := a.Logger.With("op", op.ID, "kind", op.Kind, "service", op.ServiceID)
	res := apiv1.EdgeLogOpResult{Schema: apiv1.SchemaEdgeLogOpResult, ID: op.ID}
	if op.Kind == apiv1.EdgeLogList {
		st := a.EdgeLogs.EdgeLogList(op)
		res.State = &st
	} else {
		err := a.sendEdgeLog(ctx, op)
		if err == nil {
			return // the content was the answer
		}
		if res.Code = apiv1.CodeOf(err); !res.Code.Known() {
			res.Code = apiv1.CodeInternal
		}
		res.Message = cleanText(err.Error())
		log.Warn("access log not sent", "code", res.Code, "message", res.Message)
	}
	// A controller that has seen the transfer begin ignores the result.
	if err := a.post(ctx, apiv1.EdgeLogOpResultPath(op.ID), res, nil, ""); err != nil {
		log.Warn("could not report the access log operation", "err", err)
	}
}

// sendEdgeLog streams the bytes of a read or tail to the controller.
func (a *Agent) sendEdgeLog(ctx context.Context, op apiv1.EdgeLogOp) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The controller gives up earlier; this ends a wait for a free reader.
	wait := time.AfterFunc(fileOpClaimTimeout, cancel)
	f, size, err := a.EdgeLogs.EdgeLogOpen(rctx, op)
	wait.Stop()
	if err != nil {
		return err
	}
	defer f.Close()
	u, err := a.nodeURL(apiv1.EdgeLogOpContentPath(op.ID))
	if err != nil {
		return err
	}
	// As for share files: a controller that stops taking bytes ends it.
	body := &sendReader{r: f, left: size, cancel: cancel, idle: fileSendIdle,
		tail: fileSendIdle + time.Duration(min(size, sendBuffers)*int64(time.Second)/fileSendRate)}
	body.t = time.AfterFunc(body.idle, cancel)
	defer body.t.Stop()
	req, err := http.NewRequestWithContext(rctx, http.MethodPut, u, io.NopCloser(body))
	if err != nil {
		return err
	}
	if req.ContentLength = size; size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "send the log to the controller")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d taking the log", res.StatusCode)
	}
	return nil
}
