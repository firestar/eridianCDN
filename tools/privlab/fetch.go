package main

// privlab fetch: a client on one of the lab networks. It asks a lookup
// (dialed at -lookup regardless of the URL's host, like DNS pointing the
// zone name at it), follows the 307 to the edge it names (the edge host's
// first DNS label is resolved through -map) and prints one JSON line per
// request: lookup status, redirect, edge address, status, body sha256 and,
// for https, the certificate issuer. With -direct it skips the lookup and
// GETs the URL at -lookup (an edge's TLS listener, for example).

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type fetchOut struct {
	URL          string `json:"url"`
	LookupStatus int    `json:"lookup_status,omitempty"`
	Location     string `json:"location,omitempty"`
	EdgeAddr     string `json:"edge_addr,omitempty"`
	Status       int    `json:"status"`
	Bytes        int    `json:"bytes"`
	SHA256       string `json:"sha256,omitempty"`
	Issuer       string `json:"issuer,omitempty"`
	Subject      string `json:"subject,omitempty"`
	Err          string `json:"error,omitempty"`
}

func runFetch(args []string) {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	u := fs.String("url", "", "URL to request")
	lookup := fs.String("lookup", "", "address (ip:port) the URL's host resolves to")
	mapping := fs.String("map", "", "edge host first label → ip, comma separated label=ip")
	direct := fs.Bool("direct", false, "GET the URL at -lookup and do not expect a redirect")
	httpPort := fs.String("http-port", "", "edge port for http redirects without a port (80 is forwarded to it in production)")
	httpsPort := fs.String("https-port", "", "edge port for https redirects without a port (443 is forwarded to it in production)")
	caFile := fs.String("ca", "", "PEM roots for https")
	n := fs.Int("n", 1, "requests")
	_ = fs.Parse(args)
	names := map[string]string{}
	for _, kv := range strings.Split(*mapping, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			names[k] = v
		}
	}
	var roots *x509.CertPool
	if *caFile != "" {
		b, err := os.ReadFile(*caFile)
		must(err)
		roots = x509.NewCertPool()
		roots.AppendCertsFromPEM(b)
	}
	client := func(addr string) *http.Client {
		d := &net.Dialer{Timeout: 5 * time.Second}
		return &http.Client{Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return d.DialContext(ctx, network, addr)
				}}}
	}
	enc := json.NewEncoder(os.Stdout)
	for i := 0; i < *n; i++ {
		o := fetchOut{URL: *u}
		res, err := client(*lookup).Get(*u)
		if err != nil {
			o.Err = err.Error()
			_ = enc.Encode(o)
			continue
		}
		if *direct {
			finish(&o, res)
			_ = enc.Encode(o)
			continue
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		o.LookupStatus, o.Location = res.StatusCode, res.Header.Get("Location")
		if res.StatusCode != http.StatusTemporaryRedirect {
			_ = enc.Encode(o)
			continue
		}
		loc, err := url.Parse(o.Location)
		if err != nil {
			o.Err = err.Error()
			_ = enc.Encode(o)
			continue
		}
		label, _, _ := strings.Cut(loc.Hostname(), ".")
		ip, ok := names[label]
		if !ok {
			o.Err = fmt.Sprintf("edge host %s not in -map", loc.Hostname())
			_ = enc.Encode(o)
			continue
		}
		port := loc.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[loc.Scheme]
			if loc.Scheme == "http" && *httpPort != "" {
				port = *httpPort
			}
			if loc.Scheme == "https" && *httpsPort != "" {
				port = *httpsPort
			}
		}
		o.EdgeAddr = net.JoinHostPort(ip, port)
		res, err = client(o.EdgeAddr).Get(o.Location)
		if err != nil {
			o.Err = err.Error()
			_ = enc.Encode(o)
			continue
		}
		finish(&o, res)
		_ = enc.Encode(o)
	}
}

func finish(o *fetchOut, res *http.Response) {
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	sum := sha256.Sum256(b)
	o.Status, o.Bytes, o.SHA256 = res.StatusCode, len(b), hex.EncodeToString(sum[:])
	if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
		c := res.TLS.PeerCertificates[0]
		o.Issuer, o.Subject = c.Issuer.CommonName, strings.Join(c.DNSNames, " ")
	}
}
