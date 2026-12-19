// Package acmetest is a local ACME (RFC 8555) server and certificate
// authority for tests (card 27): no public CA, DNS or network access.
// It supports accounts, orders, http-01 authorizations — validated by
// fetching the key authorization through Fetch, as a real CA would from
// the edge's port 80 — finalize and certificate download. JWS signatures
// are not verified; the account key thumbprint is, through the key
// authorization.
package acmetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// CA is a local test certificate authority.
type CA struct {
	key  *ecdsa.PrivateKey
	Cert *x509.Certificate
	DER  []byte
}

// NewCA returns a CA named cn, valid for ten years.
func NewCA(t testing.TB, cn string) *CA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &CA{key: key, Cert: c, DER: der}
}

// Pool holds only the CA certificate.
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Cert)
	return p
}

// Issue signs a server leaf for pub covering dns, valid from nb for life.
func (ca *CA) Issue(t testing.TB, pub any, nb time.Time, life time.Duration, dns ...string) []byte {
	t.Helper()
	sn, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: sn, Subject: pkix.Name{CommonName: dns[0]}, DNSNames: dns,
		NotBefore: nb, NotAfter: nb.Add(life), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// Pair returns a PEM chain (leaf, CA) and PKCS#8 key PEM for dns.
func (ca *CA) Pair(t testing.TB, nb time.Time, life time.Duration, dns ...string) (string, string) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der := ca.Issue(t, &key.PublicKey, nb, life, dns...)
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	chain := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.DER})...)
	return string(chain), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
}

// Server is the fake ACME server.
type Server struct {
	t   testing.TB
	srv *httptest.Server
	CA  *CA
	// Fetch GETs http://<domain><path> (the edge) and returns the body.
	Fetch func(domain, path string) (string, error)

	mu       sync.Mutex
	n        int
	thumbs   map[string]string
	orders   map[string]*order
	authzs   map[string]*authz
	certs    map[string][]byte
	lastBody string
	// FailValidate makes every challenge invalid; FailFinalize makes
	// finalize fail (CA outage).
	FailValidate, FailFinalize bool
	// Orders counts new orders.
	Orders int
	// Lifetime of issued certificates (default 90 days).
	Lifetime time.Duration
}

type order struct {
	ID, Status, Cert string
	Domains, Authz   []string
}

type authz struct {
	ID, Domain, Token, Status, Kid string
	Order                          *order
}

// New starts a server (closed at test cleanup).
func New(t testing.TB) *Server {
	f := &Server{t: t, CA: NewCA(t, "Fake ACME CA"), thumbs: map[string]string{}, orders: map[string]*order{},
		authzs: map[string]*authz{}, certs: map[string][]byte{}, Lifetime: 90 * 24 * time.Hour}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// URL is the directory URL.
func (f *Server) URL() string { return f.srv.URL + "/directory" }

// Count returns the number of orders so far.
func (f *Server) Count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.Orders }

// Set changes the failure switches.
func (f *Server) Set(failValidate, failFinalize bool) {
	f.mu.Lock()
	f.FailValidate, f.FailFinalize = failValidate, failFinalize
	f.mu.Unlock()
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *Server) problem(w http.ResponseWriter, status int, typ, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "urn:ietf:params:acme:error:" + typ, "detail": detail, "status": status})
}

func (f *Server) reply(w http.ResponseWriter, status int, loc string, v any) {
	if loc != "" {
		w.Header().Set("Location", f.srv.URL+loc)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *Server) orderJSON(o *order) map[string]any {
	ids := []map[string]string{}
	for _, d := range o.Domains {
		ids = append(ids, map[string]string{"type": "dns", "value": d})
	}
	az := []string{}
	for _, a := range o.Authz {
		az = append(az, f.srv.URL+"/authz/"+a)
	}
	m := map[string]any{"status": o.Status, "identifiers": ids, "authorizations": az, "finalize": f.srv.URL + "/finalize/" + o.ID,
		"expires": time.Now().Add(time.Hour).Format(time.RFC3339)}
	if o.Cert != "" {
		m["certificate"] = f.srv.URL + "/cert/" + o.Cert
	}
	return m
}

func (f *Server) authzJSON(a *authz) map[string]any {
	ch := map[string]any{"type": "http-01", "url": f.srv.URL + "/chal/" + a.ID, "token": a.Token, "status": a.Status}
	if a.Status == "invalid" {
		ch["error"] = map[string]any{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "key authorization mismatch: got " + f.lastBody}
	}
	return map[string]any{"status": a.Status, "identifier": map[string]string{"type": "dns", "value": a.Domain},
		"challenges": []any{ch, map[string]any{"type": "dns-01", "url": f.srv.URL + "/chal/dns-" + a.ID, "token": a.Token, "status": "pending"}},
		"expires":    time.Now().Add(time.Hour).Format(time.RFC3339)}
}

func (f *Server) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", f.n))
	switch r.URL.Path {
	case "/directory":
		f.reply(w, 200, "", map[string]any{"newNonce": f.srv.URL + "/nonce", "newAccount": f.srv.URL + "/account",
			"newOrder": f.srv.URL + "/order", "revokeCert": f.srv.URL + "/revoke", "keyChange": f.srv.URL + "/key",
			"meta": map[string]any{"termsOfService": f.srv.URL + "/terms"}})
		return
	case "/nonce":
		w.WriteHeader(http.StatusOK)
		return
	}
	var jws struct{ Protected, Payload string }
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &jws); err != nil || r.Method != http.MethodPost {
		f.problem(w, 400, "malformed", "want JWS POST")
		return
	}
	ph, _ := base64.RawURLEncoding.DecodeString(jws.Protected)
	var prot struct {
		Kid string `json:"kid"`
		JWK *struct {
			Crv, Kty, X, Y string
		} `json:"jwk"`
	}
	json.Unmarshal(ph, &prot)
	payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	kid := strings.TrimPrefix(prot.Kid, f.srv.URL)
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	switch parts[0] {
	case "account":
		if prot.JWK == nil {
			f.reply(w, 200, "", map[string]any{"status": "valid"})
			return
		}
		j := prot.JWK
		sum := sha256.Sum256([]byte(fmt.Sprintf(`{"crv":"%s","kty":"%s","x":"%s","y":"%s"}`, j.Crv, j.Kty, j.X, j.Y)))
		id := fmt.Sprintf("/account/%d", len(f.thumbs)+1)
		f.thumbs[id] = b64(sum[:])
		f.reply(w, 201, id, map[string]any{"status": "valid", "orders": f.srv.URL + id + "/orders"})
	case "order":
		if len(parts) == 2 {
			o := f.orders[parts[1]]
			if o == nil {
				f.problem(w, 404, "malformed", "no such order")
				return
			}
			f.refresh(o)
			f.reply(w, 200, "", f.orderJSON(o))
			return
		}
		if _, ok := f.thumbs[kid]; !ok {
			f.problem(w, 403, "unauthorized", "unknown account "+prot.Kid)
			return
		}
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		json.Unmarshal(payload, &req)
		f.Orders++
		o := &order{ID: fmt.Sprint(f.n), Status: "pending"}
		for i, id := range req.Identifiers {
			a := &authz{ID: fmt.Sprintf("%d-%d", f.n, i), Domain: id.Value, Status: "pending", Kid: kid, Order: o,
				Token: b64([]byte(fmt.Sprintf("token-%d-%d-%s", f.n, i, strings.Repeat("x", 16))))}
			f.authzs[a.ID] = a
			o.Domains, o.Authz = append(o.Domains, id.Value), append(o.Authz, a.ID)
		}
		f.orders[o.ID] = o
		f.reply(w, 201, "/order/"+o.ID, f.orderJSON(o))
	case "authz":
		a := f.authzs[parts[1]]
		if a == nil {
			f.problem(w, 404, "malformed", "no such authorization")
			return
		}
		f.reply(w, 200, "", f.authzJSON(a))
	case "chal":
		a := f.authzs[parts[1]]
		if a == nil {
			f.problem(w, 404, "malformed", "no such challenge")
			return
		}
		if a.Status == "pending" {
			want, fail := a.Token+"."+f.thumbs[a.Kid], f.FailValidate
			f.mu.Unlock()
			got, err := f.Fetch(a.Domain, "/.well-known/acme-challenge/"+a.Token)
			f.mu.Lock()
			f.lastBody = got
			if err != nil || got != want || fail {
				a.Status, a.Order.Status = "invalid", "invalid"
			} else {
				a.Status = "valid"
			}
		}
		w.Header().Add("Link", fmt.Sprintf(`<%s/authz/%s>;rel="up"`, f.srv.URL, a.ID))
		f.reply(w, 200, "", f.authzJSON(a)["challenges"].([]any)[0])
	case "finalize":
		o := f.orders[parts[1]]
		if o == nil {
			f.problem(w, 404, "malformed", "no such order")
			return
		}
		f.refresh(o)
		if o.Status != "ready" {
			f.problem(w, 403, "orderNotReady", "order is "+o.Status)
			return
		}
		if f.FailFinalize {
			o.Status = "invalid"
			f.problem(w, 500, "serverInternal", "CA signing backend unavailable")
			return
		}
		var req struct{ CSR string }
		json.Unmarshal(payload, &req)
		der, _ := base64.RawURLEncoding.DecodeString(req.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil {
			f.problem(w, 400, "badCSR", err.Error())
			return
		}
		leaf := f.CA.Issue(f.t, csr.PublicKey, time.Now().Add(-time.Minute), f.Lifetime, csr.DNSNames...)
		o.Cert, o.Status = o.ID, "valid"
		f.certs[o.ID] = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}),
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.CA.DER})...)
		f.reply(w, 200, "/order/"+o.ID, f.orderJSON(o))
	case "cert":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		w.Write(f.certs[parts[1]])
	default:
		f.problem(w, 404, "malformed", "no route "+r.URL.Path)
	}
}

// refresh moves a pending order to ready once every authorization is
// valid.
func (f *Server) refresh(o *order) {
	if o.Status != "pending" {
		return
	}
	for _, id := range o.Authz {
		if f.authzs[id].Status != "valid" {
			return
		}
	}
	o.Status = "ready"
}
