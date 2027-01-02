package v1

import (
	"fmt"
	"regexp"
	"time"
)

// Access logs of edges (contract v47, docs/edge-features-contract.md
// section 12). Edges write them to their own disk; the controller stores
// none. To read them it sends EdgeLogOps in the control response, only to
// edges reporting FeatureAccessLog; the edge answers over its own
// connection, so this works in both reach modes: a list as a result
// (EdgeLogOpResultPath), a file or the last lines as a stream
// (PUT EdgeLogOpContentPath) that the controller passes on.

// Access log schemas.
const (
	SchemaEdgeLogOpResult = "eridian.edge_log_op_result/v1" // node -> controller
	SchemaAccessLogList   = "eridian.access_log_list/v1"    // GET /api/v1/services/{id}/access-log
)

// Access log limits and names.
const (
	// MaxEdgeLogBytes bounds the logs of all services on one edge.
	MaxEdgeLogBytes = 2 << 30
	// MaxEdgeLogOps bounds the operations in one control response.
	MaxEdgeLogOps = 8
	// MaxAccessLogTail bounds the lines of a tail.
	MaxAccessLogTail = 1000
	// DefaultAccessLogFiles and MaxAccessLogFiles bound the files listed
	// per edge.
	DefaultAccessLogFiles = 100
	MaxAccessLogFiles     = 2000
	// MaxEdgeLogReadBytes bounds one file or tail on its way through the
	// controller; edges start a new file long before.
	MaxEdgeLogReadBytes = 64 << 20
	// MaxEdgeLogOpResultBytes bounds a posted result.
	MaxEdgeLogOpResultBytes = 1 << 20
	// AccessLogCurrent is the file being written.
	AccessLogCurrent = "current.jsonl"
	// HeaderAccessLogNode names the edge a log came from.
	HeaderAccessLogNode = "X-Eridian-Node"
	// PrefixEdgeLogOp identifies log operations (memory only).
	PrefixEdgeLogOp = "elop"
)

func init() { idPrefixes[PrefixEdgeLogOp] = true }

// EdgeLogOpContentPath and EdgeLogOpResultPath are the node listener routes
// of one operation (mutual TLS, the operation's edge only).
func EdgeLogOpContentPath(id string) string { return "/node/v1/edge-log-ops/" + id + "/content" }
func EdgeLogOpResultPath(id string) string  { return "/node/v1/edge-log-ops/" + id + "/result" }

// AccessLogLine is one line of an access log. It never holds a query
// string, a signature, the full Referer, cookies, authorization or other
// request headers.
type AccessLogLine struct {
	Time      time.Time `json:"time"` // when the request arrived, UTC
	ServiceID string    `json:"service_id"`
	Host      string    `json:"host"`
	Method    string    `json:"method"`
	Path      string    `json:"path"` // decoded, at most 1024 bytes
	// Status is 0 when the connection ended before an answer was sent.
	Status     int     `json:"status"`
	Bytes      int64   `json:"bytes"` // body bytes sent
	DurationMS float64 `json:"duration_ms"`
	Cache      string  `json:"cache,omitempty"`    // X-Cache of proxy services
	Encoding   string  `json:"encoding,omitempty"` // Content-Encoding sent
	Protocol   string  `json:"protocol"`           // HTTP/1.1, HTTP/2.0, HTTP/3.0
	TLS        string  `json:"tls,omitempty"`      // 1.2, 1.3
	// ClientIP follows access_log.client_ip: as it is, cut to /24 or /48,
	// or absent.
	ClientIP    string `json:"client_ip,omitempty"`
	Country     string `json:"country,omitempty"` // only with a country database
	Range       string `json:"range,omitempty"`
	RefererHost string `json:"referer_host,omitempty"`
	UserAgent   string `json:"user_agent,omitempty"` // at most 256 bytes
	Rule        string `json:"rule,omitempty"`       // name of the matched path rule
	Refused     string `json:"refused,omitempty"`    // reason of a refusal
	// RequestBytes are the request body bytes passed to the origin (site
	// mode, contract v51; never the body itself).
	RequestBytes int64 `json:"request_bytes,omitempty"`
}

// EdgeLogOpKind is what an edge does.
type EdgeLogOpKind string

const (
	EdgeLogList EdgeLogOpKind = "list" // answered with a result
	EdgeLogRead EdgeLogOpKind = "read" // one file, as stored
	EdgeLogTail EdgeLogOpKind = "tail" // the last lines, across files
)

// EdgeLogOp is one log operation for an edge (ControlResponse.EdgeLogOps).
type EdgeLogOp struct {
	ID        string        `json:"id"`
	Kind      EdgeLogOpKind `json:"kind"`
	ServiceID string        `json:"service_id"`
	// CustomerID limits the operation to lines written while the service
	// belonged to this customer; empty: every line.
	CustomerID string `json:"customer_id,omitempty"`
	File       string `json:"file,omitempty"`  // read: a name from a list
	Lines      int    `json:"lines,omitempty"` // tail
	Limit      int    `json:"limit,omitempty"` // list: files, newest first
}

var accessLogFileRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(-[0-9]{1,6})?(_cust_[0-9a-z]{26})?\.jsonl(\.gz)?$`)

// ValidateAccessLogFile checks the form of a log file's name. Edges look
// the name up in their own listing and never use it as a path.
func ValidateAccessLogFile(name string) error {
	if name != AccessLogCurrent && !accessLogFileRe.MatchString(name) {
		return NewError(CodeInvalidArgument, "file must be a name from the access log list").WithField("file")
	}
	return nil
}

// Validate checks EdgeLogOp invariants.
func (o *EdgeLogOp) Validate() error {
	if err := ValidateID(o.ID, PrefixEdgeLogOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(o.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if o.CustomerID != "" {
		if err := ValidateID(o.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if (o.File != "" && o.Kind != EdgeLogRead) || (o.Lines != 0 && o.Kind != EdgeLogTail) || (o.Limit != 0 && o.Kind != EdgeLogList) {
		return NewError(CodeInvalidArgument, "file belongs to read, lines to tail and limit to list").WithField("kind")
	}
	switch o.Kind {
	case EdgeLogList:
		if o.Limit < 1 || o.Limit > MaxAccessLogFiles {
			return Errorf(CodeInvalidArgument, "limit must be 1-%d", MaxAccessLogFiles).WithField("limit")
		}
	case EdgeLogRead:
		return ValidateAccessLogFile(o.File)
	case EdgeLogTail:
		if o.Lines < 1 || o.Lines > MaxAccessLogTail {
			return Errorf(CodeInvalidArgument, "tail must be 1-%d", MaxAccessLogTail).WithField("tail")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown kind %q", o.Kind).WithField("kind")
	}
	return nil
}

func validateEdgeLogOps(ops []EdgeLogOp) error {
	if len(ops) > MaxEdgeLogOps {
		return Errorf(CodeInvalidArgument, "at most %d log operations", MaxEdgeLogOps).WithField("edge_log_ops")
	}
	for i := range ops {
		if err := ops[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("edge_log_ops[%d].%s", i, e.Field))
		}
	}
	return nil
}

// AccessLogFile is one log file of a service on an edge.
type AccessLogFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"` // as stored
	// StartedAt is the time of the first line, EndedAt of the last write.
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	// Current: still being written.
	Current bool `json:"current,omitempty"`
}

// AccessLogState is an edge's log directory of one service.
type AccessLogState struct {
	// Files are the newest ones, newest first; Total and TotalBytes count
	// all of them.
	Files      []AccessLogFile `json:"files"`
	Total      int             `json:"total"`
	TotalBytes int64           `json:"total_bytes"`
	// OldestAt is the time of the oldest line.
	OldestAt *time.Time `json:"oldest_at,omitempty"`
	// Paused says why the edge writes no lines now (low disk space).
	Paused string `json:"paused,omitempty"`
	// Dropped counts the lines of all services that this edge could not
	// write since it started.
	Dropped uint64 `json:"dropped,omitempty"`
}

// EdgeLogOpResult is an edge's outcome of one operation, posted to
// EdgeLogOpResultPath (eridian.edge_log_op_result/v1).
type EdgeLogOpResult struct {
	Schema string `json:"schema"`
	ID     string `json:"id"`
	// Code is empty on success, else the error code (Message says why).
	Code    Code            `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	State   *AccessLogState `json:"state,omitempty"` // list
}

// Validate checks EdgeLogOpResult invariants.
func (r *EdgeLogOpResult) Validate() error {
	if err := CheckSchema(r.Schema, SchemaEdgeLogOpResult); err != nil {
		return err
	}
	if err := ValidateID(r.ID, PrefixEdgeLogOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if r.Code != "" && !r.Code.Known() {
		return Errorf(CodeInvalidArgument, "unknown code %q", r.Code).WithField("code")
	}
	if !validText(r.Message, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField("message")
	}
	s := r.State
	if s == nil {
		return nil
	}
	if len(s.Files) > MaxAccessLogFiles || s.Total < len(s.Files) || s.TotalBytes < 0 {
		return Errorf(CodeInvalidArgument, "at most %d files, counted in total", MaxAccessLogFiles).WithField("state.files")
	}
	if !validText(s.Paused, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "paused must be at most %d printable bytes", maxMessageLen).WithField("state.paused")
	}
	for i := range s.Files {
		if err := ValidateAccessLogFile(s.Files[i].Name); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("state.files[%d].name", i))
		}
		if s.Files[i].Size < 0 {
			return NewError(CodeInvalidArgument, "size must not be negative").WithField(fmt.Sprintf("state.files[%d].size", i))
		}
	}
	return nil
}

// AccessLogNodeState says whether an edge's logs can be read now.
type AccessLogNodeState string

const (
	AccessLogNodeOK          AccessLogNodeState = "ok"
	AccessLogNodeOffline     AccessLogNodeState = "offline"     // its logs stay on it until it is back
	AccessLogNodeUnsupported AccessLogNodeState = "unsupported" // a version without access logs
	AccessLogNodeError       AccessLogNodeState = "error"       // see message
)

// AccessLogNode is one edge of an AccessLogList.
type AccessLogNode struct {
	NodeID  string             `json:"node_id"`
	Name    string             `json:"name"`
	State   AccessLogNodeState `json:"state"`
	Message string             `json:"message,omitempty"`
	// Log is present in state ok.
	Log *AccessLogState `json:"log,omitempty"`
}

// AccessLogList answers GET /api/v1/services/{id}/access-log
// (eridian.access_log_list/v1), read live from the edges.
type AccessLogList struct {
	Schema    string `json:"schema"`
	ServiceID string `json:"service_id"`
	// Enabled: the service has logging on. Older files stay readable for
	// their retention time after it was turned off.
	Enabled bool            `json:"enabled"`
	Nodes   []AccessLogNode `json:"nodes"`
}

// Alerts of edges that drop log lines (EdgeReport.LogDropped): condition and
// source; the key is the condition, ":" and the node ID.
const (
	AlertAccessLogDropped = "access_log_dropped"
	AlertSourceAccessLog  = "access_log"
)
