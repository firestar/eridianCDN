package main

import (
	"bytes"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// reply scripts one origin answer. The zero value answers 200 with an
// empty body.
type reply struct {
	status  int
	hdr     map[string]string
	cookies []string
	body    []byte
	delay   time.Duration // before the headers
	// spread paces the body over this long (0: at once).
	spread time.Duration
	// cut closes the connection after this many body bytes (0: never).
	cut int
	// stall stops sending after this many body bytes and holds the
	// connection open until the client leaves (0: never).
	stall int
	// chunked leaves Content-Length out.
	chunked bool
	// ranges lets the origin answer Range requests itself.
	ranges bool
}

type seen struct {
	method, query string
	header        http.Header
	at            time.Time
}

// origin is a scriptable HTTP server: a script per path (and a default)
// decides each answer when the request arrives, and every request is
// counted. stop makes its port refuse connections.
type origin struct {
	name, addr string

	mu       sync.Mutex
	def      func(*http.Request) reply
	scripts  map[string]func(*http.Request) reply
	reqs     map[string][]seen
	canceled map[string]int // requests whose client left early
	srv      *http.Server
}

func newOrigin(name, addr string) *origin {
	o := &origin{name: name, addr: addr}
	o.reset()
	return o
}

// reset drops scripts and counts and starts the listener if stopped.
func (o *origin) reset() {
	o.mu.Lock()
	o.scripts, o.reqs, o.canceled = map[string]func(*http.Request) reply{}, map[string][]seen{}, map[string]int{}
	o.def = func(r *http.Request) reply {
		if r.URL.Path == "/healthz" {
			return reply{status: 204}
		}
		return reply{status: 200, hdr: map[string]string{"Cache-Control": "max-age=600"}, body: []byte(o.name + ":" + r.URL.RequestURI())}
	}
	o.mu.Unlock()
	must(o.start())
}

func (o *origin) start() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.srv != nil {
		return nil
	}
	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		return err
	}
	o.srv = &http.Server{Handler: http.HandlerFunc(o.serve), ReadHeaderTimeout: 5 * time.Second}
	go o.srv.Serve(ln)
	return nil
}

func (o *origin) stop() {
	o.mu.Lock()
	srv := o.srv
	o.srv = nil
	o.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// on scripts path with fn; set with a fixed reply.
func (o *origin) on(path string, fn func(*http.Request) reply) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.scripts[path] = fn
}

func (o *origin) set(path string, r reply) { o.on(path, func(*http.Request) reply { return r }) }

// setDefault scripts every path without its own script.
func (o *origin) setDefault(fn func(*http.Request) reply) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.def = fn
}

// count is the number of requests for path (all methods).
func (o *origin) count(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.reqs[path])
}

// gets is the number of GET requests for path.
func (o *origin) gets(path string) (n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range o.reqs[path] {
		if r.method == http.MethodGet {
			n++
		}
	}
	return n
}
func (o *origin) left(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.canceled[path]
}

// last is the latest request for path.
func (o *origin) last(path string) seen {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rs := o.reqs[path]; len(rs) > 0 {
		return rs[len(rs)-1]
	}
	return seen{header: http.Header{}}
}

func (o *origin) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.reqs[r.URL.Path] = append(o.reqs[r.URL.Path], seen{method: r.Method, query: r.URL.RawQuery, header: r.Header.Clone(), at: time.Now()})
	fn := o.scripts[r.URL.Path]
	if fn == nil {
		fn = o.def
	}
	o.mu.Unlock()
	rp := fn(r) // decided on arrival: a slow answer carries the content of then
	gone := func() {
		o.mu.Lock()
		o.canceled[r.URL.Path]++
		o.mu.Unlock()
	}
	wait := func(d time.Duration) bool {
		select {
		case <-r.Context().Done():
			gone()
			return false
		case <-time.After(d):
			return true
		}
	}
	if rp.delay > 0 && !wait(rp.delay) {
		return
	}
	h := w.Header()
	for k, v := range rp.hdr {
		h.Set(k, v)
	}
	for _, c := range rp.cookies {
		h.Add("Set-Cookie", c)
	}
	if et := h.Get("Etag"); et != "" && r.Header.Get("If-None-Match") == et {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if rp.ranges {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(rp.body))
		return
	}
	if !rp.chunked && rp.status != http.StatusNoContent {
		h.Set("Content-Length", strconv.Itoa(len(rp.body)))
	}
	if rp.status == 0 {
		rp.status = http.StatusOK
	}
	w.WriteHeader(rp.status)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	body, end := rp.body, 0
	if rp.cut > 0 {
		body, end = body[:rp.cut], 1
	} else if rp.stall > 0 {
		body, end = body[:rp.stall], 2
	}
	const parts = 32
	step := max(len(body)/parts, 1)
	for len(body) > 0 {
		n := min(step, len(body))
		if rp.spread == 0 {
			n = min(len(body), 256<<10)
		}
		if _, err := w.Write(body[:n]); err != nil {
			gone()
			return
		}
		body = body[n:]
		if rp.spread > 0 {
			rc.Flush()
			if !wait(rp.spread / parts) {
				return
			}
		}
	}
	switch end {
	case 1:
		rc.Flush()
		panic(http.ErrAbortHandler) // closes the connection mid-body
	case 2:
		rc.Flush()
		wait(15 * time.Minute)
	default:
		if rp.chunked {
			rc.Flush()
		}
	}
}

// etagged is a cacheable 200 with an ETag naming its version.
func etagged(version string, maxAge int, body []byte) reply {
	return reply{hdr: map[string]string{"Cache-Control": "max-age=" + strconv.Itoa(maxAge), "Etag": `"` + version + `"`,
		"Content-Type": "application/octet-stream"}, body: body}
}

func pathHost(addr string) string { return "http://" + strings.TrimSuffix(addr, "/") }
