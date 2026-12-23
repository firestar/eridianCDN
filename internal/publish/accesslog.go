package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// Access logs (package G, contract section 12). Not built: nothing is
// written.

const accessLogBuilt = false

// logPlan is access_log as compiled for one service.
type logPlan struct{}

func compileLog(sv *apiv1.NodeService) (*logPlan, error) { return nil, sv.AccessLog.Validate() }

// logRecord is the line of one request while it runs.
type logRecord struct{}

// startLog is step 5. With logging on it sets st.rec and returns a writer
// that counts, and a function that finishes the record (step 20). It wraps
// the connection's own writer, so it sees the bytes and headers sent. The
// function runs also when the response is aborted (http.ErrAbortHandler).
func (e *Edge) startLog(w http.ResponseWriter, r *http.Request, st *reqState) (http.ResponseWriter, func()) {
	return w, nil
}

// logDropped counts lines dropped since the process started.
func (e *Edge) logDropped() uint64 { return 0 }

func previewAccessLog(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
