package publish

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
)

// Compression (package A, contract section 6): which body a client gets.
// variants.go makes and keeps the compressed ones.

const compressionBuilt = true

const (
	codingGzip   = "gzip"
	codingBrotli = "br"
	identity     = "identity"
)

// compressionPlan is compression as compiled for one service; nil: off.
type compressionPlan struct{ br bool }

func compileCompression(sv *apiv1.NodeService) (*compressionPlan, error) {
	if err := sv.Compression.Validate(); err != nil || sv.Compression == nil {
		return nil, err
	}
	switch sv.Compression.Mode {
	case apiv1.CompressionGzip:
		return &compressionPlan{}, nil
	case apiv1.CompressionGzipBr:
		return &compressionPlan{br: true}, nil
	}
	return nil, nil
}

// offers reports whether the service has variants in coding.
func (c *compressionPlan) offers(coding string) bool {
	return c != nil && (coding == codingGzip || (coding == codingBrotli && c.br))
}

// ---- negotiation ----

// codingQ is the weight, in thousandths, that Accept-Encoding headers give
// a coding by name or with "*"; -1: not mentioned. A weight that cannot be
// read counts as 0, and of several the lowest counts: when in doubt the
// client gets a body it can read.
func codingQ(accept []string, coding string) int {
	named, star := -1, -1
	for _, v := range accept {
		for v != "" {
			var part string
			part, v, _ = strings.Cut(v, ",")
			name, params, _ := strings.Cut(part, ";")
			name = strings.TrimSpace(name)
			switch {
			case name == "":
			case name == "*":
				star = lowest(star, weight(params))
			case strings.EqualFold(name, coding) || (coding == codingGzip && strings.EqualFold(name, "x-gzip")):
				named = lowest(named, weight(params))
			}
		}
	}
	if named >= 0 {
		return named
	}
	return star
}

func lowest(old, q int) int {
	if old < 0 {
		return q
	}
	return min(old, q)
}

// weight reads the parameters after a coding: "q=0.5" is 500.
func weight(params string) int {
	params = strings.TrimSpace(params)
	if params == "" {
		return 1000
	}
	k, v, ok := strings.Cut(params, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
		return 0
	}
	whole, frac, _ := strings.Cut(strings.TrimSpace(v), ".")
	if len(frac) > 3 || (whole != "0" && whole != "1") {
		return 0
	}
	n := 0
	for i := range 3 {
		n *= 10
		if i < len(frac) {
			if frac[i] < '0' || frac[i] > '9' {
				return 0
			}
			n += int(frac[i] - '0')
		}
	}
	if whole == "1" {
		if n != 0 {
			return 0
		}
		return 1000
	}
	return n
}

// negotiate picks the variant for a client: the highest weight wins, then
// br before gzip before the plain body ("").
func (c *compressionPlan) negotiate(accept []string) string {
	best, coding := 0, ""
	if c.br {
		if q := codingQ(accept, codingBrotli); q > best {
			best, coding = q, codingBrotli
		}
	}
	if q := codingQ(accept, codingGzip); q > best {
		best, coding = q, codingGzip
	}
	if codingQ(accept, identity) > best {
		return ""
	}
	return coding
}

// contentCoding is the Content-Encoding of h in lower case, without
// "identity"; several are joined with commas.
func contentCoding(h http.Header) string {
	vs := h["Content-Encoding"]
	if len(vs) == 0 {
		return ""
	}
	var out []string
	for _, c := range strings.Split(strings.ToLower(strings.Join(vs, ",")), ",") {
		switch c = strings.TrimSpace(c); c {
		case "", identity:
		case "x-gzip":
			out = append(out, codingGzip)
		default:
			out = append(out, c)
		}
	}
	return strings.Join(out, ",")
}

// wantsDecoded reports whether r's client must get a body stored in coding
// (gzip or br) decoded. With compression on: it does not accept coding, but
// the plain body. With compression off it must also name another coding:
// scripts and downloaders send nothing or "identity" (wget) and Chrome's
// media requests "identity;q=1, *;q=0", and all of them load the stored
// bytes today.
func wantsDecoded(r *http.Request, plan *compressionPlan, coding string) bool {
	accept, sent := r.Header["Accept-Encoding"]
	if plan == nil && !namesCoding(accept) {
		return false
	}
	return !sent || codingQ(accept, coding) <= 0 && codingQ(accept, identity) != 0
}

// namesCoding reports whether Accept-Encoding headers name a coding other
// than identity.
func namesCoding(accept []string) bool {
	for _, v := range accept {
		for v != "" {
			var part string
			part, v, _ = strings.Cut(v, ",")
			name, _, _ := strings.Cut(part, ";")
			if name = strings.TrimSpace(name); name != "" && name != "*" && !strings.EqualFold(name, identity) {
				return true
			}
		}
	}
	return false
}

// archive reports whether the file at path is itself an archive or a
// compressed file: decoding it would change the file. (.svgz is an image
// that browsers need decoded.)
func archive(path, contentType string) bool {
	path = strings.ToLower(path)
	for _, ext := range []string{".gz", ".tgz", ".br", ".zst"} {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	t, _, _ := strings.Cut(contentType, ";")
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "application/gzip", "application/x-gzip", "application/x-tar", "application/x-gtar", "application/x-brotli":
		return true
	}
	return false
}

// varyDecoded returns the coding of the 200 or 206 answer to r with headers
// h when some clients get it decoded, and says so in Vary; else "".
func varyDecoded(r *http.Request, h http.Header) string {
	coding := contentCoding(h)
	if !decodable(coding) || archive(r.URL.Path, h.Get("Content-Type")) {
		return ""
	}
	addVary(h, "Accept-Encoding")
	return coding
}

// compressible reports whether a content type is worth compressing.
func compressible(contentType string) bool {
	t, _, _ := strings.Cut(contentType, ";")
	t = strings.ToLower(strings.TrimSpace(t))
	if strings.HasPrefix(t, "text/") || strings.HasSuffix(t, "+json") || strings.HasSuffix(t, "+xml") {
		return true
	}
	switch t {
	case "application/javascript", "application/json", "application/xml", "application/wasm", "font/ttf", "font/otf":
		return true
	}
	return false
}

// codedTag is the entity tag of a body in another coding: suffix goes
// before the closing quote. Without a usable tag it is made from id, or
// empty when that is empty, too.
func codedTag(tag, suffix, id string) string {
	if n := len(tag); n >= 2 && tag[n-1] == '"' && (tag[0] == '"' || (n >= 4 && strings.HasPrefix(tag, `W/"`))) {
		return tag[:n-1] + "-" + suffix + `"`
	}
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return `"` + hex.EncodeToString(sum[:12]) + "-" + suffix + `"`
}

// ---- bodies on disk ----

// writeVariant is step 18 for a body on disk: it answers with a compressed
// variant or a decoded body, or reports false to send ent as it is. It runs
// for every service, because a client may exclude the encoding a body is
// stored in (section 6.4).
func (e *Edge) writeVariant(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity) bool {
	h, plan := w.Header(), st.rt.rules.compression
	coding := contentCoding(h)
	if coding == "" && plan == nil {
		return false
	}
	if plan != nil {
		if !setType(h, ent) {
			return false
		}
		if compressible(h.Get("Content-Type")) {
			addVary(h, "Accept-Encoding")
		} else if coding == "" {
			return false
		}
	}
	if coding != "" {
		coding = varyDecoded(r, h)
		return coding != "" && wantsDecoded(r, plan, coding) && e.writeDecoded(w, r, st, ent, coding)
	}
	if e.Proxy == nil || r.Header.Get("Range") != "" || ent.size < variantMinSize || ent.size > variantMaxSize {
		return false
	}
	if _, ok := parseCacheControl(h["Cache-Control"])["no-transform"]; ok {
		return false
	}
	if coding = plan.negotiate(r.Header["Accept-Encoding"]); coding == "" {
		return false
	}
	id := ent.identity()
	key := variantKey(st.rt.svc.ServiceID, id, coding)
	f, size, ok := e.Proxy.variant(key)
	if !ok {
		if r.Method == http.MethodGet {
			e.Proxy.queueVariant(key, st.rt.svc.ServiceID, coding, ent)
		}
		return false
	}
	defer f.Close()
	h.Set("Content-Encoding", coding)
	h.Set("Etag", codedTag(h.Get("Etag"), coding, id))
	// ServeContent leaves the length out when there is an encoding, and
	// always offers ranges.
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	hw := &hookWriter{ResponseWriter: w, before: func(h http.Header, status int) {
		if status == http.StatusOK {
			h.Set("Accept-Ranges", "none")
		} else { // 412 has no body
			h.Del("Content-Length")
			h.Del("Content-Encoding")
		}
	}}
	http.ServeContent(hw, r, "", ent.mod, f)
	return true
}

// setType sets the content type http.ServeContent would find for ent.
func setType(h http.Header, ent *entity) bool {
	if _, ok := h["Content-Type"]; ok {
		return true
	}
	t := mime.TypeByExtension(filepath.Ext(ent.name))
	if t == "" {
		b := make([]byte, 512)
		n, _ := io.ReadFull(ent.file, b)
		t = http.DetectContentType(b[:n])
		if _, err := ent.file.Seek(0, io.SeekStart); err != nil {
			return false
		}
	}
	h.Set("Content-Type", t)
	return true
}

// ---- decoding (section 6.4) ----
//
// Decoding must never make an answer fail that would load without it:
// whatever cannot be decoded is sent as the origin labelled it.

func decodable(coding string) bool { return coding == codingGzip || coding == codingBrotli }

// writeDecoded sends a stored encoded body to a client that excludes the
// encoding; false: send ent as it is.
func (e *Edge) writeDecoded(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity, coding string) bool {
	h := w.Header()
	if r.Header.Get("Range") != "" {
		// Parts are of the stored body. When the whole one is due after all
		// (If-Range), it is decoded like any other.
		pc := &preconditions{ResponseWriter: w}
		http.ServeContent(pc, r, "", ent.mod, ent.file)
		if !pc.passed {
			return true
		}
		if _, err := ent.file.Seek(0, io.SeekStart); err != nil {
			return false
		}
		r2 := *r
		r2.Header = r.Header.Clone()
		r2.Header.Del("Range")
		r = &r2
	}
	d, err := e.startDecoding(r, st, ent.file, ent.size, coding, true)
	if err != nil {
		if e.decodeBusy(w, st, err) {
			return true
		}
		_, err = ent.file.Seek(0, io.SeekStart)
		return err != nil // then ent cannot be sent either; ServeContent would say so
	}
	defer d.close()
	h.Del("Content-Encoding")
	h.Set("Etag", codedTag(h.Get("Etag"), identity, ent.identity()))
	// ServeContent decides about conditional requests; the empty body
	// stands for the one of unknown length.
	pc := &preconditions{ResponseWriter: w}
	http.ServeContent(pc, r, "", ent.mod, strings.NewReader(""))
	if !pc.passed {
		return true
	}
	h.Set("Accept-Ranges", "none")
	h.Del("Content-Length")
	d.send(w, r)
	return true
}

// preconditions keeps back a 200 answer and notes that it was due.
type preconditions struct {
	http.ResponseWriter
	passed bool
}

var errKeptBack = errors.New("answer kept back")

func (p *preconditions) WriteHeader(status int) {
	if status == http.StatusOK {
		p.passed = true
		return
	}
	p.ResponseWriter.WriteHeader(status)
}

func (p *preconditions) Write(b []byte) (int, error) {
	if p.passed {
		return 0, errKeptBack
	}
	return p.ResponseWriter.Write(b)
}

// ReadFrom keeps sendfile for the answers that go through.
func (p *preconditions) ReadFrom(r io.Reader) (int64, error) {
	if p.passed {
		return 0, errKeptBack
	}
	return io.Copy(p.ResponseWriter, r)
}

// relayDecoded is step 18 for an uncached origin answer. The headers to
// send are in w, the status is not written. True: it answered. False: the
// caller sends resp.Body, which gives what the origin sent. Either way the
// caller closes resp.Body, which may be another one than before.
func (e *Edge) relayDecoded(w http.ResponseWriter, r *http.Request, st *reqState, resp *http.Response) bool {
	h, plan := w.Header(), st.rt.rules.compression
	if plan != nil && (resp.StatusCode == http.StatusNotModified || compressible(h.Get("Content-Type"))) {
		addVary(h, "Accept-Encoding")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false
	}
	coding := varyDecoded(r, h)
	if coding == "" || resp.StatusCode != http.StatusOK || resp.ContentLength == 0 || resp.ContentLength > decodeLimit(st) || !wantsDecoded(r, plan, coding) {
		return false
	}
	var d *decoding
	if r.Method != http.MethodHead {
		// Its start is kept until it is known to decode.
		in := &replayReader{r: resp.Body, mem: decodeShare{service: st.rt.svc.ServiceID}}
		replayed := false
		defer func() {
			if !replayed {
				in.stop()
			}
		}()
		var err error
		if d, err = e.startDecoding(r, st, in, resp.ContentLength, coding, false); err != nil {
			if e.decodeBusy(w, st, err) {
				return true
			}
			resp.Body, replayed = in.replay(resp.Body), true
			return false
		}
		in.stop()
		defer d.close()
	}
	h.Del("Content-Encoding")
	h.Del("Content-Length")
	h.Set("Accept-Ranges", "none")
	if t := codedTag(h.Get("Etag"), identity, ""); t != "" {
		h.Set("Etag", t)
	} else {
		h.Del("Etag")
	}
	if d == nil {
		w.WriteHeader(http.StatusOK)
		return true
	}
	d.send(w, r)
	return true
}

// replayMax bounds what is kept of a body until its first block is decoded.
const replayMax = 1 << 20

// replayReader keeps what is read from r, so that it can be sent as it was.
// What it keeps is counted in mem.
type replayReader struct {
	r    io.Reader
	got  []byte
	err  error // of r, other than io.EOF
	done bool  // nothing is kept any more
	mem  decodeShare
}

func (p *replayReader) Read(b []byte) (int, error) {
	if p.done {
		return p.r.Read(b)
	}
	if len(p.got) == cap(p.got) {
		size := min(max(2*len(p.got), 4<<10), replayMax)
		if size == len(p.got) {
			return 0, errors.New("no decoded data in the first MiB")
		}
		if !p.mem.grow(int64(size - len(p.got))) {
			return 0, errDecodeBusy
		}
		p.got = append(make([]byte, 0, size), p.got...)
	}
	n, err := p.r.Read(b[:min(len(b), cap(p.got)-len(p.got))])
	p.got = append(p.got, b[:n]...)
	if err != nil && err != io.EOF {
		p.err = err
	}
	return n, err
}

func (p *replayReader) stop() {
	p.done, p.got = true, nil
	p.mem.release()
}

// replay is the body from its start, a read error included. It must be
// closed.
func (p *replayReader) replay(body io.ReadCloser) io.ReadCloser {
	var rest io.Reader = body
	if p.err != nil {
		rest = failedReader{p.err}
	}
	return &replayedBody{in: p, rest: rest, body: body}
}

// replayedBody gives what in kept, then rest.
type replayedBody struct {
	in   *replayReader
	at   int
	rest io.Reader
	body io.Closer
}

func (p *replayedBody) Read(b []byte) (int, error) {
	if p.at < len(p.in.got) {
		n := copy(b, p.in.got[p.at:])
		p.at += n
		return n, nil
	}
	if !p.in.done {
		p.at = 0
		p.in.stop()
	}
	return p.rest.Read(b)
}

func (p *replayedBody) Close() error {
	p.at = 0
	p.in.stop()
	return p.body.Close()
}

var (
	errDecodedTooLarge = errors.New("the decoded body is too large")
	errDecodeBusy      = errors.New("too many bodies are being decoded")
)

// maxDecoded is the least bound of a decoded body (a variable for tests).
var maxDecoded int64 = apiv1.DefaultMaxObjectBytes

// decodeLimit bounds a decoded body. A small max_object_bytes is meant for
// the disk; it must not cut off a body whose encoded form is allowed.
func decodeLimit(st *reqState) int64 {
	if c := st.rt.svc.Cache; c != nil {
		return max(c.MaxObjectBytes, maxDecoded)
	}
	return maxDecoded
}

// decodeBusy answers 503 when err says that there is no memory to decode
// and the service compresses. Other services send the body as it is.
func (e *Edge) decodeBusy(w http.ResponseWriter, st *reqState, err error) bool {
	if st.rt.rules.compression == nil || !errors.Is(err, errDecodeBusy) {
		return false
	}
	dropEntity(w.Header())
	st.relayed = false // the edge's own error
	unavailable(w, "too many bodies are being decoded on this edge")
	return true
}

// decoding is a body whose first block was decoded.
type decoding struct {
	dec   io.Reader
	buf   []byte
	n     int   // decoded bytes in buf
	err   error // after them: nil or io.EOF
	limit int64
	mem   decodeShare
	fail  func(error)
}

func (d *decoding) close() { d.mem.release() }

// startDecoding decodes the first block of src (size bytes, -1 if unknown);
// nothing has been sent when it fails. whole reads a full block, which a
// slow origin's stream must not wait for.
func (e *Edge) startDecoding(r *http.Request, st *reqState, src io.Reader, size int64, coding string, whole bool) (*decoding, error) {
	in := &readErrors{Reader: src}
	d := &decoding{limit: decodeLimit(st), mem: decodeShare{service: st.rt.svc.ServiceID}, fail: func(err error) {
		if in.err != nil {
			err = in.err
		}
		if originContext(r).Err() == nil {
			e.log().Warn("cannot decode an origin's body", "service", st.rt.svc.ServiceID, "coding", coding, "err", err)
		}
	}}
	if size > d.limit {
		return nil, errDecodedTooLarge
	}
	var (
		err error
		ok  bool
	)
	defer func() {
		if !ok { // also when a decoder panics
			d.close()
		}
	}()
	if d.dec, err = newDecoder(r, in, coding, &d.mem); err != nil {
		d.fail(err)
		return nil, err
	}
	d.buf = make([]byte, decodeBlock)
	for idle := 0; d.err == nil && d.n < len(d.buf) && (whole || d.n == 0); {
		var k int
		k, d.err = d.dec.Read(d.buf[d.n:])
		if d.n += k; k > 0 {
			idle = 0
		} else if idle++; d.err == nil && idle == 100 {
			d.err = io.ErrNoProgress
		}
	}
	if d.err != nil && d.err != io.EOF {
		d.fail(d.err)
		return nil, d.err
	}
	ok = true
	return d, nil
}

// A client that takes its data too slowly must not keep a decoder: it may
// take decodeStall for one block, and decodeSlow in all plus a second for
// every decodeRate bytes. Time spent waiting for the origin does not count.
// (Variables for tests.)
var (
	decodeStall = 2 * time.Minute
	decodeSlow  = 10 * time.Minute
)

const decodeRate = 4 << 10

// send answers 200 with the decoded body. When a later block cannot be
// decoded, or the client is too slow, the connection is broken off, so that
// the body never looks complete.
func (d *decoding) send(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	var writing time.Duration
	n, err, total := d.n, d.err, int64(d.n)
	for idle := 0; ; {
		if total > d.limit {
			err = errDecodedTooLarge
		} else if n > 0 {
			idle = 0
			start := time.Now()
			may := min(decodeStall, decodeSlow+time.Duration(total/decodeRate)*time.Second-writing)
			_ = rc.SetWriteDeadline(start.Add(may))
			_, werr := w.Write(d.buf[:n])
			_ = rc.SetWriteDeadline(time.Time{})
			took := time.Since(start)
			if writing += took; werr != nil {
				if took >= may {
					panic(http.ErrAbortHandler) // HTTP/3 would end the body properly
				}
				return // the client left
			}
		} else if idle++; err == nil && idle == 100 {
			err = io.ErrNoProgress
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			d.fail(err)
			panic(http.ErrAbortHandler) // deferred accounting runs; servers do not log it
		}
		n, err = d.dec.Read(d.buf)
		total += int64(n)
	}
}

// decodeWait is how long a request waits for a share of decodeMemory.
const decodeWait = 2 * time.Second

// newDecoder reads the start of src. mem holds the decoder's memory; the
// caller releases it once the decoder is done with, also after an error.
func newDecoder(r *http.Request, src io.Reader, coding string, mem *decodeShare) (io.Reader, error) {
	if coding == codingGzip {
		if !waitGrow(r, mem, gzipDecoderMemory) {
			return nil, errDecodeBusy
		}
		zr, err := gzip.NewReader(src)
		return zr, noEOF(err)
	}
	var first [1]byte
	if _, err := io.ReadFull(src, first[:]); err != nil {
		return nil, noEOF(err)
	}
	window, err := brotliWindowSize(first[0])
	if err != nil {
		return nil, err
	}
	if !waitGrow(r, mem, window+brotliDecoderMemory) {
		return nil, errDecodeBusy
	}
	return brotli.NewReader(io.MultiReader(bytes.NewReader(first[:]), src)), nil
}

// waitGrow waits up to decodeWait until mem can grow by n.
func waitGrow(r *http.Request, mem *decodeShare, n int64) bool {
	for end := time.Now().Add(decodeWait); !mem.grow(n); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) || r.Context().Err() != nil {
			return false
		}
	}
	return true
}

func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// brotliWindowSize reads the window size from a stream's first byte (RFC
// 7932 section 9.1).
func brotliWindowSize(b byte) (int64, error) {
	bits := 16
	if b&1 != 0 {
		if n := int(b >> 1 & 7); n != 0 {
			bits = 17 + n
		} else if m := int(b >> 4 & 7); m == 0 {
			bits = 17
		} else if m == 1 {
			return 0, fmt.Errorf("brotli: invalid window")
		} else {
			bits = 8 + m
		}
	}
	return 1 << bits, nil
}

func dropEntity(h http.Header) {
	for _, k := range []string{"Content-Encoding", "Content-Length", "Content-Language", "Content-Disposition", "Content-Range", "Accept-Ranges",
		"Etag", "Last-Modified", "Expires"} {
		h.Del(k)
	}
	h.Set("Cache-Control", "no-store")
}

// ---- origin requests ----

// passthroughEncoding is the Accept-Encoding an uncached request sends to
// the origin ("" = none, the origin answers uncompressed). Range requests
// always get the plain body, and so does HEAD where a GET would go through
// the cache, whose fills ask for the plain body.
func passthroughEncoding(r *http.Request, svc *apiv1.NodeService) string {
	if svc.Compression == nil || r.Header.Get("Range") != "" || (r.Method == http.MethodHead && svc.Cache != nil) {
		return ""
	}
	plan, _ := compileCompression(svc)
	if plan == nil {
		return ""
	}
	accept := r.Header["Accept-Encoding"]
	br := plan.br && codingQ(accept, codingBrotli) > 0
	switch gz := codingQ(accept, codingGzip) > 0; {
	case plan.negotiate(accept) == "":
		return ""
	case br && gz:
		return "br, gzip"
	case br:
		return "br"
	default:
		return "gzip"
	}
}

func previewCompression(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
