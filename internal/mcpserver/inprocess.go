package mcpserver

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

// HandlerController calls a controller API handler in process (the remote
// transport, card MCP5): no network hop and no bearer token. Attach binds
// each request to the caller (for the controller: auth.WithDelegated with
// a principal resolved for this call); requests never carry an
// Authorization header or cookie, so nothing the MCP client sent is passed
// on.
type HandlerController struct {
	// API serves /api/v1/... (the controller's protected API mux).
	API http.Handler
	// Attach returns ctx carrying the caller, or an error (typically
	// unauthenticated) that fails the call. Anonymous requests skip it.
	Attach func(ctx context.Context) (context.Context, error)
	// URL is the public base URL reported by Endpoint.
	URL string
	// Transport names the transport in User-Agent and audit (default
	// "streamable-http").
	Transport string
	// RemoteAddr is reported to the API as the request's peer (audit
	// client_ip): the MCP client's address. Default "in-process:0".
	RemoteAddr string
}

// Endpoint implements Controller.
func (h *HandlerController) Endpoint() Endpoint {
	return Endpoint{URL: h.URL, TLS: strings.HasPrefix(h.URL, "https://"), Transport: "in-process"}
}

// Call implements Controller with the same path rules, size cap and error
// decoding as Client.Call.
func (h *HandlerController) Call(ctx context.Context, r Request, out any) error {
	if err := checkPath(r.Path); err != nil {
		return err
	}
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	if !r.Anonymous {
		if h.Attach == nil {
			return errNoCredential
		}
		var err error
		if ctx, err = h.Attach(ctx); err != nil {
			return err
		}
	}
	var body io.Reader = http.NoBody
	enc, ctype, err := r.encode()
	if err != nil {
		return err
	}
	if enc != nil {
		body = enc
	}
	u := url.URL{Path: r.Path, RawQuery: r.Query.Encode()}
	if dec, err := url.PathUnescape(r.Path); err == nil {
		u.Path, u.RawPath = dec, r.Path
	}
	req, err := http.NewRequestWithContext(ctx, method, u.RequestURI(), body)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "build request")
	}
	req.RequestURI = u.RequestURI()
	req.Host = "eridian.internal"
	req.RemoteAddr = h.RemoteAddr
	if req.RemoteAddr == "" {
		req.RemoteAddr = "in-process:0"
	}
	r.addHeaders(req)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if r.IfMatch != "" {
		req.Header.Set("If-Match", r.IfMatch)
	}
	ac, _ := AuditFrom(ctx)
	tr := h.Transport
	if tr == "" {
		tr = "streamable-http"
	}
	req.Header.Set("User-Agent", UserAgent+"/"+buildinfo.Version()+" ("+tr+"; tool="+ac.Tool+")")
	if ac.RequestID != "" {
		req.Header.Set("X-Request-Id", ac.RequestID)
	}
	rec := &recorder{header: http.Header{}}
	if err := serve(h.API, rec, req); err != nil {
		return err
	}
	if rec.over {
		return apiv1.NewError(apiv1.CodeResourceExhausted, "controller answer exceeds 8 MiB; narrow the request")
	}
	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}
	data := rec.buf.Bytes()
	if status < 200 || status > 299 {
		return decodeAPIError(status, data)
	}
	return decodeAnswer(status, rec.header, data, out)
}

// serve runs the handler. One that cuts its answer off
// (http.ErrAbortHandler, as net/http servers accept) fails the call: no
// server is here to recover it.
func serve(api http.Handler, w http.ResponseWriter, r *http.Request) (err error) {
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			err = apiv1.NewError(apiv1.CodeUnavailable, "controller answer interrupted")
		}
	}()
	api.ServeHTTP(w, r)
	return nil
}

// recorder is a bounded in-memory http.ResponseWriter.
type recorder struct {
	header http.Header
	status int
	buf    bytes.Buffer
	over   bool
}

func (w *recorder) Header() http.Header { return w.header }

func (w *recorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *recorder) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.buf.Len()+len(p) > maxResponse {
		w.over = true
		return 0, io.ErrShortWrite
	}
	return w.buf.Write(p)
}
