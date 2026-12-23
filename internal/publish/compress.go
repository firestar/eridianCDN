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
	"sync/atomic"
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

// acceptsCoding reports whether the client can read coding. Without an
// Accept-Encoding header it can only read plain bodies: the RFC allows any
// coding then, but clients that send none (curl, scripts) decode none.
func acceptsCoding(accept []string, coding string) bool {
	for _, c := range strings.Split(coding, ",") {
		if codingQ(accept, c) <= 0 {
			return false
		}
	}
	return true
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

func addVary(h http.Header) {
	for _, v := range h["Vary"] {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name == "*" || strings.EqualFold(name, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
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
// variant, a decoded body, 406 or 502, or reports false to send ent as it
// is. It runs for every service, because a stored Content-Encoding the
// client does not accept must be decoded (section 6.4).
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
			addVary(h)
		} else if coding == "" {
			return false
		}
	}
	accept := r.Header["Accept-Encoding"]
	if coding != "" {
		if acceptsCoding(accept, coding) {
			return false
		}
		e.writeDecoded(w, r, st, ent, coding)
		return true
	}
	if e.Proxy == nil || r.Header.Get("Range") != "" || ent.size < variantMinSize || ent.size > variantMaxSize {
		return false
	}
	if _, ok := parseCacheControl(h["Cache-Control"])["no-transform"]; ok {
		return false
	}
	if coding = plan.negotiate(accept); coding == "" {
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

func decodable(accept []string, coding string) bool {
	return (coding == codingGzip || coding == codingBrotli) && codingQ(accept, identity) != 0
}

// writeDecoded sends a stored encoded body to a client that cannot read it.
func (e *Edge) writeDecoded(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity, coding string) {
	h := w.Header()
	addVary(h)
	if !decodable(r.Header["Accept-Encoding"], coding) {
		notAcceptable(w)
		return
	}
	h.Del("Content-Encoding")
	h.Set("Etag", codedTag(h.Get("Etag"), identity, ent.identity()))
	if r.Header.Get("Range") != "" {
		r2 := *r
		r2.Header = r.Header.Clone()
		r2.Header.Del("Range")
		r = &r2
	}
	// ServeContent decides about conditional requests; the empty body
	// stands for the one of unknown length.
	pc := &preconditions{ResponseWriter: w}
	http.ServeContent(pc, r, "", ent.mod, strings.NewReader(""))
	if !pc.passed {
		return
	}
	h.Set("Accept-Ranges", "none")
	if ent.size == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	h.Del("Content-Length")
	e.sendDecoded(w, r, st, ent.file, ent.size, coding, http.StatusOK, true)
}

// preconditions keeps back a 200 answer and notes that it was due.
type preconditions struct {
	http.ResponseWriter
	passed bool
}

func (p *preconditions) WriteHeader(status int) {
	if status == http.StatusOK {
		p.passed = true
		return
	}
	p.ResponseWriter.WriteHeader(status)
}

func (p *preconditions) Write(b []byte) (int, error) {
	if p.passed {
		return len(b), nil
	}
	return p.ResponseWriter.Write(b)
}

// relayDecoded is step 18 for an uncached origin answer. The headers to
// send are in w, the status is not written. True: it answered; the caller
// closes resp.Body.
func (e *Edge) relayDecoded(w http.ResponseWriter, r *http.Request, st *reqState, resp *http.Response) bool {
	h := w.Header()
	coding := contentCoding(h)
	if st.rt.rules.compression != nil && (resp.StatusCode == http.StatusNotModified || compressible(h.Get("Content-Type"))) {
		addVary(h)
	}
	accept := r.Header["Accept-Encoding"]
	if coding == "" || resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent || acceptsCoding(accept, coding) {
		return false
	}
	addVary(h)
	head := r.Method == http.MethodHead
	if !head && (resp.ContentLength == 0 || resp.Body == http.NoBody) {
		h.Del("Content-Encoding") // of nothing
		return false
	}
	// A part of an encoded body cannot be decoded.
	if !decodable(accept, coding) || resp.StatusCode == http.StatusPartialContent {
		notAcceptable(w)
		return true
	}
	h.Del("Content-Encoding")
	h.Del("Content-Length")
	h.Set("Accept-Ranges", "none")
	if t := codedTag(h.Get("Etag"), identity, ""); t != "" {
		h.Set("Etag", t)
	} else {
		h.Del("Etag")
	}
	if head {
		w.WriteHeader(resp.StatusCode)
		return true
	}
	e.sendDecoded(w, r, st, resp.Body, resp.ContentLength, coding, resp.StatusCode, false)
	return true
}

var (
	errDecodedTooLarge = errors.New("the decoded body is larger than the largest cacheable object")
	errDecodeBusy      = errors.New("too many bodies are being decoded")
)

// sendDecoded decodes src (size bytes, -1 if unknown) while sending it. The
// other headers are set. When its first block cannot be decoded the answer
// is 502; later the connection is broken off, so that the body never looks
// complete. whole reads a full first block, which a slow origin's stream
// must not wait for.
func (e *Edge) sendDecoded(w http.ResponseWriter, r *http.Request, st *reqState, src io.Reader, size int64, coding string, status int, whole bool) {
	limit := int64(apiv1.DefaultMaxObjectBytes)
	if c := st.rt.svc.Cache; c != nil && c.MaxObjectBytes > 0 {
		limit = c.MaxObjectBytes
	}
	in := &readErrors{Reader: src}
	fail := func(err error) {
		if in.err != nil {
			err = in.err
		}
		if originContext(r).Err() == nil {
			e.log().Warn("cannot decode an origin's body", "service", st.rt.svc.ServiceID, "coding", coding, "err", err)
		}
	}
	var (
		dec     io.Reader
		release func()
		err     error = errDecodedTooLarge
	)
	if size <= limit {
		dec, release, err = newDecoder(r, in, coding)
	}
	if release != nil {
		defer release()
	}
	buf, n := make([]byte, 32<<10), 0
	for idle := 0; err == nil && n < len(buf) && (whole || n == 0); {
		var k int
		k, err = dec.Read(buf[n:])
		if n += k; k > 0 {
			idle = 0
		} else if idle++; err == nil && idle == 100 {
			err = io.ErrNoProgress
		}
	}
	total := int64(n)
	if total > limit {
		err = errDecodedTooLarge
	}
	if err != nil && err != io.EOF {
		fail(err)
		dropEntity(w.Header())
		if errors.Is(err, errDecodeBusy) {
			unavailable(w, "too many bodies are being decoded on this edge")
			return
		}
		writeStatus(w, http.StatusBadGateway, apiv1.CodeUnavailable, "the origin's compressed answer cannot be decoded")
		return
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	for idle := 0; ; {
		if n > 0 {
			idle = 0
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client left
			}
		} else if idle++; err == nil && idle == 100 {
			err = io.ErrNoProgress
		}
		if err == io.EOF {
			return
		}
		if err == nil {
			if n, err = dec.Read(buf); total+int64(n) > limit {
				err = errDecodedTooLarge
			}
			total += int64(n)
			if err == nil || err == io.EOF {
				continue
			}
		}
		fail(err)
		panic(http.ErrAbortHandler) // deferred accounting runs; servers do not log it
	}
}

// decodeMemory bounds the windows of all brotli decoders at work. A stream
// names its window, up to 16 MiB, and a client that reads slowly keeps it.
const decodeMemory = 64 << 20

// decodeWait is how long a request waits for a share of decodeMemory.
const decodeWait = 2 * time.Second

var decodeInUse atomic.Int64

// newDecoder reads the start of src. release, unless nil, must be called
// once the decoder is done with.
func newDecoder(r *http.Request, src io.Reader, coding string) (io.Reader, func(), error) {
	if coding == codingGzip {
		zr, err := gzip.NewReader(src) // window of 32 KiB
		return zr, nil, noEOF(err)
	}
	var first [1]byte
	if _, err := io.ReadFull(src, first[:]); err != nil {
		return nil, nil, noEOF(err)
	}
	window, err := brotliWindowSize(first[0])
	if err != nil {
		return nil, nil, err
	}
	for end := time.Now().Add(decodeWait); ; {
		if decodeInUse.Add(window) <= decodeMemory {
			break
		}
		decodeInUse.Add(-window)
		if time.Now().After(end) || r.Context().Err() != nil {
			return nil, nil, errDecodeBusy
		}
		time.Sleep(50 * time.Millisecond)
	}
	return brotli.NewReader(io.MultiReader(bytes.NewReader(first[:]), src)), func() { decodeInUse.Add(-window) }, nil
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

func notAcceptable(w http.ResponseWriter) {
	dropEntity(w.Header())
	writeStatus(w, http.StatusNotAcceptable, apiv1.CodeInvalidArgument, "the origin's answer has a content encoding the client does not accept")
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
