package main

// privlab cloud: the lab's public-network "internet" services, all mocks.
//
//	:4566   AWS EC2/STS/SSM API (internal/cloud/aws/awsmock). RunInstances maps
//	        each new instance onto the next real VM container (its public IP)
//	        and hands the instance's user data to that VM's first-boot agent.
//	:8080   instance metadata for the VMs (/lab/vm/<ip>/userdata, /console:
//	        like cloud-init fetching user data and the serial console log).
//	:8443   HTTPS package mirror (the controller downloads packages here and
//	        pushes them to servers over SSH; servers download nothing).
//	:14000  ACME CA (internal/certs/acmetest), dns-01 validated against
//	:53     the authoritative DNS (internal/acmedns/dnstest, UDP+TCP, RFC 2136
//	        updates with TSIG) for example.test.
//
// Files for the orchestrator go to -out: pkg-ca.pem (package mirror CA),
// acme-ca.pem (ACME CA root), info.json.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"eridian/internal/acmedns/dnstest"
	"eridian/internal/certs/acmetest"
	"eridian/internal/cloud/aws/awsmock"
)

// labTB lets the test mocks run outside go test.
type labTB struct{}

func (labTB) Helper()           {}
func (labTB) Cleanup(func())    {}
func (labTB) Fatal(args ...any) { log.Fatal(args...) }

// vmSlot is one VM container waiting for (or running) an instance.
type vmSlot struct {
	IP, InstanceID, UserData string
	Console                  string
	Fetched                  bool
}

func runCloud(args []string) {
	fs := flag.NewFlagSet("cloud", flag.ExitOnError)
	addr := fs.String("addr", "198.51.100.10", "this host's public address")
	vmList := fs.String("vms", "198.51.100.21", "VM container addresses, comma separated, used in order")
	pkgDir := fs.String("pkgdir", "/lab/pkgs", "package files served on :8443")
	out := fs.String("out", "/run/privlab", "output directory")
	_ = fs.Parse(args)
	log.SetFlags(log.Ltime)
	must(os.MkdirAll(*out, 0o755))

	var mu sync.Mutex
	vms := strings.Split(*vmList, ",")
	slots := map[string]*vmSlot{}
	for _, ip := range vms {
		slots[ip] = &vmSlot{IP: ip}
	}

	// AWS API mock: instances land on the VM containers in order.
	aws := awsmock.New()
	aws.PageSize = 50
	aws.PublicIPFor = func(serial int) string {
		if serial-1 < len(vms) {
			return vms[serial-1]
		}
		return "203.0.113.250" // no VM left: unreachable, the engine times out
	}
	aws.OnRun = func(inst awsmock.Inst) {
		aws.SetState(inst.ID, "running")
		mu.Lock()
		defer mu.Unlock()
		if s := slots[inst.PublicIP]; s != nil {
			s.InstanceID, s.UserData = inst.ID, inst.UserData
			log.Printf("instance %s → VM %s (user data %d bytes)", inst.ID, inst.PublicIP, len(inst.UserData))
		}
	}
	serve(*addr+":4566", logged("aws", aws))

	// Instance metadata + console.
	meta := http.NewServeMux()
	meta.HandleFunc("GET /lab/vm/{ip}/userdata", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := slots[r.PathValue("ip")]
		var ud string
		if s != nil && s.UserData != "" {
			ud, s.Fetched = s.UserData, true
		}
		mu.Unlock()
		if ud == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, ud)
	})
	meta.HandleFunc("POST /lab/vm/{ip}/console", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		s := slots[r.PathValue("ip")]
		id := ""
		if s != nil {
			s.Console, id = string(b), s.InstanceID
		}
		mu.Unlock()
		if id == "" {
			http.Error(w, "no instance on this VM", http.StatusConflict)
			return
		}
		aws.SetConsole(id, string(b))
		log.Printf("console of %s (%s): %d bytes", id, r.PathValue("ip"), len(b))
	})
	meta.HandleFunc("GET /lab/vms", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(slots)
	})
	serve(*addr+":8080", logged("meta", meta))

	// HTTPS package mirror with its own CA.
	caPEM, cert := labTLS(*addr)
	must(os.WriteFile(filepath.Join(*out, "pkg-ca.pem"), caPEM, 0o644))
	ln, err := tls.Listen("tcp", *addr+":8443", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	must(err)
	go func() {
		_ = (&http.Server{Handler: logged("pkgs", http.FileServer(http.Dir(*pkgDir))), ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
	}()

	// DNS + ACME CA.
	dns := dnstest.NewOn(labTB{}, *addr+":53", *addr+":8053", "example.test")
	ca := acmetest.NewOn(labTB{}, *addr+":14000", cert) // https: a non-loopback directory must be
	ca.LookupTXT = func(name string) ([]string, error) { return dns.TXT(name), nil }
	ca.Fetch = func(domain, path string) (string, error) { return "", errors.New("http-01 not used in the lab") }
	must(os.WriteFile(filepath.Join(*out, "acme-ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.CA.DER}), 0o644))
	info := map[string]any{
		"aws":            "http://" + *addr + ":4566",
		"meta":           "http://" + *addr + ":8080",
		"packages":       "https://" + *addr + ":8443/",
		"acme_directory": ca.URL(),
		"dns":            dns.DNSAddr(),
		"dns_tcp":        dns.TCPAddr(),
		"tsig_name":      dns.TSIGName,
		"rfc2136":        dns.Credential("rfc2136"),
		"aws_credential": map[string]any{"access_key_id": awsmock.AccessKey, "secret_access_key": awsmock.Secret, "regions": []string{"us-east-1"}},
		"aws_image":      awsmock.AMIDebian,
		"aws_subnet":     awsmock.SubnetUSE,
	}
	b, _ := json.MarshalIndent(info, "", "  ")
	must(os.WriteFile(filepath.Join(*out, "info.json"), b, 0o644))
	// Stats for the orchestrator (orders, validations, RFC 2136 updates).
	go func() {
		for range time.Tick(time.Second) {
			st := map[string]any{"acme_orders": ca.Count(), "acme_dns01_validated": ca.Validated("dns-01"),
				"rfc2136_updates": dns.Calls("rfc2136.update")}
			b, _ := json.Marshal(st)
			_ = os.WriteFile(filepath.Join(*out, "stats.json"), b, 0o644)
		}
	}()
	log.Printf("mock cloud ready on %s", *addr)
	fmtReady()
	ctx, stop := signal.NotifyContext(cancelCtx(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
}

func serve(addr string, h http.Handler) {
	ln, err := net.Listen("tcp", addr)
	must(err)
	go func() { _ = (&http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}).Serve(ln) }()
}

func logged(name string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s %s from %s", name, r.Method, r.URL.Path, r.RemoteAddr)
		h.ServeHTTP(w, r)
	})
}

// labTLS makes a CA and a server certificate for ip.
func labTLS(ip string) ([]byte, tls.Certificate) {
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "privlab package mirror CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	must(err)
	caCert, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: ip},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		IPAddresses: []net.IP{net.ParseIP(ip)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	must(err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
