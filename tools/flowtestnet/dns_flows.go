//go:build linux

package main

// Flow 19 (card D8, docs/dns-contract.md section 16): hosted DNS with real
// processes. The controller is dnsctl (dns_lab.go); nodes are the eridian
// binary of this build, and in 19p/19u also 1.2.1.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
)

const hostedName = "hosted.flow.test"

// dnsState is what the parts of flow 19 share.
var dnsState struct {
	once     sync.Once
	ns1, ns2 *nsNode
	ns3      *nsNode // the controller-dialed server (19p)
	dom      apiv1.DNSDomain
	mcp      *mcp.ClientSession
	eridian  apiv1.DNSProvider // provider kind eridian (19c)
	ipNode   map[string]*node  // public IP -> node (19c)
}

// nss are the servers of the hosted domain.
func nss() []*nsNode {
	out := []*nsNode{dnsState.ns1, dnsState.ns2}
	if dnsState.ns3 != nil {
		out = append(out, dnsState.ns3)
	}
	return out
}

// dnsBase turns two nameservers on and hosts hosted.flow.test on them
// (once, whichever part runs first).
func (c *cluster) dnsBase() {
	dnsState.once.Do(func() {
		dnsState.ipNode = map[string]*node{}
		dnsState.ns1 = c.enableNS(c.byName["sfo-edge-01"], "ns1.nsflow.test", "127.0.1.11")
		dnsState.ns2 = c.enableNS(c.byName["lax-edge-01"], "ns2.nsflow.test", "127.0.1.12")
		c.until(120*time.Second, "both nameservers to listen", func() bool { return c.listening(dnsState.ns1) && c.listening(dnsState.ns2) })
		c.owner.must("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: hostedName,
			Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{dnsState.ns1.n.id, dnsState.ns2.n.id}}, &dnsState.dom)
		c.applyDNS(&dnsState.dom, "flow 19: first records",
			upsert("www", apiv1.RecordA, 60, "192.0.2.10"),
			upsert("@", apiv1.RecordTXT, 300, "v=spf1 -all"),
			upsert("@", apiv1.RecordMX, 300, "10 mail."+hostedName),
			upsert("mail", apiv1.RecordA, 300, "192.0.2.25"))
		c.dns.delegate(hostedName, "ns1.nsflow.test", "ns2.nsflow.test")
	})
}

// flowDNS runs one part of flow 19.
func (c *cluster) flowDNS(p, oldNode string) {
	c.dnsBase()
	switch p {
	case "19h":
		c.dnsHosting()
	case "19o":
		c.dnsControllerDown()
	case "19d":
		c.dnsOneDown()
	case "19c":
		c.dnsCertificate()
	case "19m":
		c.dnsMove()
	case "19p":
		c.dnsPrivate(oldNode)
	case "19a":
		c.dnsAutoNames()
	case "19s":
		c.dnsSecurity()
	case "19l":
		c.dnsLoad()
	}
}

// ---- 19h: hosting and editing ----

func (c *cluster) dnsHosting() {
	d := &dnsState.dom
	var ok bool
	var ev string
	wait := c.until(30*time.Second, "both nameservers to serve the domain", func() bool {
		ok, ev = serves(nss(), "www."+hostedName, dns.TypeA, d.Serial, "192.0.2.10")
		return ok
	})
	check("19.10", "domain hosted on two nameservers: both answer over UDP and TCP, authoritative, with the domain's serial", ok,
		"after %s: %s", wait, ev)

	res := c.applyDNS(d, "flow 19: console edit", upsert("www", apiv1.RecordA, 60, "192.0.2.11"))
	t0 := time.Now()
	waitFor(30*time.Second, func() bool {
		ok, ev = serves(nss(), "www."+hostedName, dns.TypeA, res.Serial, "192.0.2.11")
		return ok
	})
	check("19.11", "edit through the API the console uses: both nameservers answer the new value and serial over UDP and TCP", ok,
		"serial %d after %s: %s", res.Serial, time.Since(t0).Round(100*time.Millisecond), ev)

	dnsState.mcp = c.mcpClient("cluster.read", "dns.read", "dns.edit")
	args := map[string]any{"domain": hostedName, "comment": "flow 19: MCP edit",
		"changes": []map[string]any{{"op": "upsert", "name": "www", "type": "A", "ttl": 60, "values": []string{"192.0.2.12"}}}}
	var first, second struct {
		Applied      bool `json:"applied"`
		Confirmation *struct {
			Code string `json:"code"`
		} `json:"confirmation"`
		Result *apiv1.DNSChangeResult `json:"result"`
	}
	err := tool(dnsState.mcp, "eridian_dns_changes", args, &first)
	gated := err == nil && !first.Applied && first.Confirmation != nil && first.Confirmation.Code != ""
	if gated {
		addSecret("MCP confirmation", first.Confirmation.Code)
		args["confirm"] = first.Confirmation.Code
		err = tool(dnsState.mcp, "eridian_dns_changes", args, &second)
	}
	applied := err == nil && second.Applied && second.Result != nil
	var serial uint32
	if applied {
		serial = second.Result.Serial
		t0 = time.Now()
		waitFor(30*time.Second, func() bool {
			ok, ev = serves(nss(), "www."+hostedName, dns.TypeA, serial, "192.0.2.12")
			return ok
		})
	}
	check("19.12", "edit through MCP (eridian mcp stdio, preview then confirm): both nameservers answer it over UDP and TCP", gated && applied && ok,
		"confirmation asked %t, applied %t (err %v), serial %d after %s: %s", gated, applied, err, serial, time.Since(t0).Round(100*time.Millisecond), ev)

	var hist struct {
		Items []apiv1.DNSHistoryEntry `json:"items"`
	}
	c.owner.must("GET", "/api/v1/dns/domains/"+d.ID+"/history?limit=10", nil, &hist)
	var kinds []string
	for _, h := range hist.Items {
		kinds = append(kinds, fmt.Sprintf("%d:%s:%s:%s", h.Seq, h.Kind, h.Actor.Kind, h.Comment))
	}
	check("19.13", "history names both edits and who made them", len(hist.Items) >= 3 && hist.Items[0].Comment == "flow 19: MCP edit" &&
		hist.Items[1].Comment == "flow 19: console edit", "%s", strings.Join(kinds, ", "))
}

// ---- 19o: controller outage ----

func (c *cluster) dnsControllerDown() {
	d := c.domain(dnsState.dom.ID)
	want := values(mustAsk(dnsState.ns1.listen, "www."+hostedName, dns.TypeA), dns.TypeA)
	c.ctl.kill()
	time.Sleep(3 * time.Second)
	ok, ev := serves(nss(), "www."+hostedName, dns.TypeA, d.Serial, want...)
	check("19.20", "controller down: both nameservers keep answering the last content", ok, "%s", ev)

	n := dnsState.ns1.n
	n.stop()
	c.start(&n.proc)
	var took time.Duration
	t0 := time.Now()
	ok = waitFor(30*time.Second, func() bool {
		ok, ev = serves([]*nsNode{dnsState.ns1}, "www."+hostedName, dns.TypeA, d.Serial, want...)
		return ok
	})
	took = time.Since(t0).Round(100 * time.Millisecond)
	check("19.21", "controller down: a nameserver restarted answers from its disk copy before the controller is back", ok,
		"%s answered %s after its start: %s", n.name, took, ev)

	c.start(&c.ctl)
	c.waitController()
	c.until(90*time.Second, "both nameservers to report again", func() bool { return c.listening(dnsState.ns1) && c.listening(dnsState.ns2) })
	res := c.applyDNS(&dnsState.dom, "flow 19: after the outage", upsert("www", apiv1.RecordA, 60, "192.0.2.13"))
	t0 = time.Now()
	waitFor(60*time.Second, func() bool {
		ok, ev = serves(nss(), "www."+hostedName, dns.TypeA, res.Serial, "192.0.2.13")
		return ok
	})
	check("19.22", "controller back: a change reaches both nameservers", ok, "serial %d after %s: %s", res.Serial, time.Since(t0).Round(100*time.Millisecond), ev)
}

func mustAsk(addr, name string, t uint16) *dns.Msg {
	r, err := ask53(addr, "udp", name, t)
	if err != nil {
		must(fmt.Errorf("query %s at %s: %v", name, addr, err))
	}
	return r
}

// ---- 19d: one nameserver down ----

// resolve asks the servers in order, as a stub resolver walking a
// domain's NS set does (2 s each), and returns the first answer.
func resolve(servers []string, name string, t uint16) (*dns.Msg, string, error) {
	var last error
	for _, s := range servers {
		r, err := ask53(s, "udp", name, t)
		if err == nil && r.Rcode == dns.RcodeSuccess {
			return r, s, nil
		}
		last = err
		if err == nil {
			last = fmt.Errorf("%s answered %s", s, dns.RcodeToString[r.Rcode])
		}
	}
	return nil, "", last
}

func (c *cluster) dnsOneDown() {
	d := &dnsState.dom
	n := dnsState.ns2.n
	n.stop()
	ok := true
	var ev []string
	for i := range 10 {
		r, by, err := resolve([]string{dnsState.ns2.listen, dnsState.ns1.listen}, "www."+hostedName, dns.TypeA)
		ok = ok && err == nil && len(values(r, dns.TypeA)) == 1
		if i == 0 {
			ev = append(ev, fmt.Sprintf("answered by %s: %v (err %v)", by, values(r, dns.TypeA), err))
		}
	}
	check("19.30", "one nameserver down: clients walking the NS set still resolve (10 of 10)", ok, "%s", strings.Join(ev, "; "))

	key := apiv1.AlertDNSNameserverDown + ":" + d.ID
	var a *apiv1.Alert
	t0 := time.Now()
	raised := waitFor(10*time.Minute, func() bool {
		a = c.alert(key)
		return a != nil && a.State == apiv1.AlertOpen
	})
	msg := ""
	if a != nil {
		msg = a.Message
	}
	check("19.31", "one nameserver down: alert dns_nameserver_down raised after its 5 minute grace", raised && strings.Contains(msg, n.name),
		"after %s: %q", time.Since(t0).Round(time.Second), msg)

	c.start(&n.proc)
	t0 = time.Now()
	var sev string
	back := waitFor(60*time.Second, func() bool {
		var ok bool
		ok, sev = serves([]*nsNode{dnsState.ns2}, "www."+hostedName, dns.TypeA, c.domain(d.ID).Serial, values(mustAsk(dnsState.ns1.listen, "www."+hostedName, dns.TypeA), dns.TypeA)...)
		return ok
	})
	resolved := waitFor(4*time.Minute, func() bool {
		a = c.alert(key)
		return a != nil && a.State == apiv1.AlertResolved
	})
	check("19.32", "nameserver back: answers the current serial, the alert is resolved", back && resolved,
		"answering %t (%s), alert resolved %t after %s", back, sev, resolved, time.Since(t0).Round(time.Second))
}

// ---- 19c: zone and wildcard certificate on a hosted domain ----

func (c *cluster) dnsCertificate() {
	d := &dnsState.dom
	// Public addresses of the SFO servers (loopback aliases the client maps
	// back to each server's port).
	for i, name := range []string{"sfo-edge-01", "sfo-edge-02", "sfo-lookup-01", "sfo-lookup-02"} {
		n := c.byName[name]
		ip := fmt.Sprintf("127.0.1.%d", 21+i)
		dnsState.ipNode[ip] = n
		if n.edge {
			_, hp, _ := net.SplitHostPort(n.http)
			_, sp, _ := net.SplitHostPort(n.https)
			c.setReach(n, apiv1.ReachAddress{Role: apiv1.ReachRoleEdgeHTTP, LAN: n.http, Public: ip + ":" + hp},
				apiv1.ReachAddress{Role: apiv1.ReachRoleEdgeHTTPS, LAN: n.https, Public: ip + ":" + sp})
		} else {
			_, hp, _ := net.SplitHostPort(n.http)
			c.setReach(n, apiv1.ReachAddress{Role: apiv1.ReachRoleLookupHTTP, LAN: n.http, Public: ip + ":" + hp})
		}
	}
	c.owner.must("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "eridian-nameservers",
		Kind: apiv1.DNSEridian, Zones: []string{hostedName}}, &dnsState.eridian)
	c.applyDNS(d, "flow 19: files name", upsert("files", apiv1.RecordCNAME, 60, "sfo-edge-01.edge."+hostedName))

	// The CA reads the challenge from the domain's own nameservers.
	c.acme.LookupTXT = func(name string) ([]string, error) {
		r, err := ask53(dnsState.ns1.listen, "udp", name, dns.TypeTXT)
		if err != nil {
			return nil, err
		}
		return values(r, dns.TypeTXT), nil
	}
	before := c.acme.Validated("dns-01")
	names := []string{"files." + hostedName, "*.edge." + hostedName}
	var ch []apiv1.CertificateChallenge
	for _, n := range names {
		ch = append(ch, apiv1.CertificateChallenge{Domain: n, Type: apiv1.ChallengeDNS01, DNSProviderID: dnsState.eridian.ID})
	}
	var crt apiv1.Certificate
	c.owner.must("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "hosted-wildcard",
		Source: apiv1.CertificateManaged, Domains: names, Challenges: ch}, &crt)
	t0 := time.Now()
	issued := waitFor(6*time.Minute, func() bool {
		c.owner.must("GET", "/api/v1/certificates/"+crt.ID, nil, &crt)
		return crt.State == apiv1.CertificateActive
	})
	var recs apiv1.DNSRecordList
	c.owner.must("GET", "/api/v1/dns/domains/"+d.ID+"/records?q=_acme-challenge", nil, &recs)
	check("19.40", "wildcard certificate issued with DNS-01 records written into the hosted domain and removed after", issued &&
		c.acme.Validated("dns-01")-before >= 2 && len(recs.Items) == 0,
		"state %s after %s (%+v); dns-01 validations %d; _acme-challenge sets left %d", crt.State, time.Since(t0).Round(time.Second), crt.Renewal,
		c.acme.Validated("dns-01")-before, len(recs.Items))
	if !issued {
		return
	}

	sv := c.service(apiv1.ServiceRequest{Name: "hosted", Domains: []string{"files." + hostedName}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS},
		IndexDocument: "index.html", Origin: apiv1.ServiceOrigin{ShareID: c.share}, TLS: &apiv1.ServiceTLS{CertificateID: crt.ID, HTTP2: true}})
	var z apiv1.ZoneRoute
	c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: c.sites["SFO"].ID,
		Hostname: "app." + hostedName, EdgeDomain: "edge." + hostedName, LookupNodeIDs: c.lookupIDs(), Strategy: apiv1.StrategyWeightedRoundRobin,
		DNS: &apiv1.ZoneDNS{ProviderID: dnsState.eridian.ID, TTL: 60}}, &z)
	c.changed()
	var zs apiv1.ZoneDNSStatus
	synced := waitFor(2*time.Minute, func() bool {
		c.owner.call("POST", "/api/v1/zones/"+z.ID+"/dns/sync", 0, nil, &zs)
		return zs.InSync > 0 && zs.InSync == len(zs.Records)
	})
	c.owner.must("GET", "/api/v1/dns/domains/"+d.ID+"/records", nil, &recs)
	owned := 0
	for _, s := range recs.Items {
		if s.Owner == apiv1.OwnerZone && s.OwnerRef == z.ID {
			owned++
		}
	}
	check("19.41", "zone route on the hosted domain: its address records are written there, owner zone", synced && owned == zs.InSync,
		"zone records in sync %d of %d; sets owned by the zone %d", zs.InSync, len(zs.Records), owned)

	// A client that only has the Eridian nameservers.
	acmeOnly := x509.NewCertPool()
	acmeOnly.AddCert(c.acme.CA.Cert)
	server := []string{dnsState.ns1.listen, dnsState.ns2.listen}
	fetch := func(host, path string) (string, error) {
		r, _, err := resolve(server, host, dns.TypeA)
		if err != nil {
			return "", fmt.Errorf("resolve %s: %v", host, err)
		}
		ips := values(r, dns.TypeA)
		if len(ips) == 0 {
			return "", fmt.Errorf("resolve %s: no address (%s)", host, short(r, nil))
		}
		n := dnsState.ipNode[ips[0]]
		if n == nil {
			return "", fmt.Errorf("resolve %s: %v is no server of the run", host, ips)
		}
		tr := &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, RootCAs: acmeOnly},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, n.https)
			}}
		defer tr.CloseIdleConnections()
		res, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Get("https://" + host + path)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		issuer := ""
		if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
			issuer = res.TLS.PeerCertificates[0].Issuer.CommonName
		}
		return fmt.Sprintf("%s %v -> %s %d %q (issuer %s)", host, ips, n.name, res.StatusCode, strings.TrimSpace(string(b)), issuer), nil
	}
	var e1, e2, e3 string
	var err1, err2, err3 error
	good := waitFor(2*time.Minute, func() bool {
		// The zone: the lookup the name points at redirects to an edge
		// host, also resolved through the Eridian nameservers.
		r, _, err := resolve(server, "app."+hostedName, dns.TypeA)
		if err != nil || len(values(r, dns.TypeA)) == 0 {
			err1 = fmt.Errorf("resolve app: %v %s", err, short(r, err))
			return false
		}
		lk := dnsState.ipNode[values(r, dns.TypeA)[0]]
		if lk == nil {
			err1 = fmt.Errorf("app -> %v", values(r, dns.TypeA))
			return false
		}
		hr := do(request{addr: lk.http, host: "app." + hostedName, path: "/index.html"})
		u, err := url.Parse(hr.h.Get("Location"))
		if hr.status != 307 || err != nil {
			err1 = fmt.Errorf("lookup %s: %s", lk.name, hr)
			return false
		}
		e1, err1 = fetch(u.Hostname(), u.RequestURI())
		e2, err2 = fetch("files."+hostedName, "/index.html")
		e3, err3 = fetch("sfo-edge-02.edge."+hostedName, "/docs/guide.txt")
		return err1 == nil && err2 == nil && err3 == nil && strings.Contains(e1, " 200 ") && strings.Contains(e2, " 200 ") && strings.Contains(e3, " 200 ")
	})
	check("19.42", "a file fetched over HTTPS using only Eridian DNS: zone name -> lookup -> edge host, CNAME into the zone, wildcard edge host; certificate from the CA, nothing else trusted",
		good, "%s (%v); %s (%v); %s (%v)", e1, err1, e2, err2, e3, err3)
}

// ---- 19m: moving from a DNS provider and back ----

func (c *cluster) dnsMove() {
	l := c.dns
	const zone = "moved.flow.test"
	l.cf.SetRecord(zone, "A", 300, "192.0.2.50")
	l.cf.SetRecord("www."+zone, "CNAME", 300, zone)
	l.cf.SetRecord(zone, "MX", 3600, "10 mail."+zone)
	l.cf.SetRecord("mail."+zone, "A", 3600, "192.0.2.51")
	l.cf.SetRecord(zone, "TXT", 3600, "v=spf1 mx -all")
	addSecret("Cloudflare token", l.cf.CloudflareToken)
	cd, _ := json.Marshal(l.cf.Credential("cloudflare"))
	var cred apiv1.StoredCredential
	c.owner.must("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "Cloudflare (mock)", Data: cd, CredentialReauth: apiv1.CredentialReauth{Password: password}}, &cred)
	var cf apiv1.DNSProvider
	c.owner.must("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cloudflare-mock",
		Kind: apiv1.DNSCloudflare, AuthRef: cred.ID, Zones: []string{zone}}, &cf)
	c.owner.must("POST", "/api/v1/dns-providers/"+cf.ID+"/test", nil, &cf)

	// A zone route whose records Eridian keeps at the provider (its own
	// service: one route per service and site).
	var z apiv1.ZoneRoute
	msv := c.siteService("moved", "www."+zone)
	c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: msv.ID, SiteID: c.sites["SFO"].ID,
		Hostname: "cdn." + zone, EdgeDomain: "e." + zone, LookupNodeIDs: c.lookupIDs(), Strategy: apiv1.StrategyWeightedRoundRobin,
		DNS: &apiv1.ZoneDNS{ProviderID: cf.ID, TTL: 60}}, &z)
	c.changed()
	zoneSync := func() apiv1.ZoneDNSStatus {
		var zs apiv1.ZoneDNSStatus
		c.owner.call("POST", "/api/v1/zones/"+z.ID+"/dns/sync", 0, nil, &zs)
		return zs
	}
	c.until(2*time.Minute, "zone records at the provider", func() bool { zs := zoneSync(); return zs.InSync > 0 && zs.InSync == len(zs.Records) })
	atProvider := cfRecords(l, zone)
	writes := cfWrites(l)

	// Import into a hosted domain of the same name.
	var md apiv1.DNSDomain
	c.owner.must("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: zone, Backend: apiv1.DNSBackendEridian,
		NameserverNodeIDs: []string{dnsState.ns1.n.id, dnsState.ns2.n.id}}, &md)
	var pv apiv1.DNSChangePreview
	c.owner.must("POST", "/api/v1/dns/domains/"+md.ID+"/import", apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportProvider,
		ProviderID: cf.ID}, &pv)
	imported := 0
	var res apiv1.DNSChangeResult
	if pv.ChangeSet != nil && len(pv.Problems) == 0 {
		imported = len(pv.ChangeSet.Changes)
		c.owner.must("POST", "/api/v1/dns/domains/"+md.ID+"/changes", *pv.ChangeSet, &res)
	}
	var warns []string
	for _, w := range append(pv.Warnings, pv.Skipped...) {
		warns = append(warns, w.Code)
	}
	check("19.50", "import from the provider: every record set becomes a hosted set", imported >= 6 && res.HistorySeq > 0,
		"%d changes, problems %v, warnings/skipped %v", imported, pv.Problems, warns)

	md = c.domain(md.ID)
	var mc apiv1.DNSMoveCheck
	ready := waitFor(60*time.Second, func() bool {
		c.owner.must("POST", "/api/v1/dns/domains/"+md.ID+"/move-check", nil, &mc)
		return mc.Ready
	})
	var diff []string
	for _, r := range mc.Records {
		if r.State != apiv1.MoveSame {
			diff = append(diff, fmt.Sprintf("%s/%s %s %v %v %s", r.Name, r.Type, r.State, r.Current, r.Eridian, r.Error))
		}
	}
	check("19.51", "compare before the switch: the Eridian nameservers answer every set the provider's nameservers answer", ready && mc.Same >= 6,
		"same %d, differing %d, current %v, eridian %s %v", mc.Same, mc.Differing, mc.CurrentNS, mc.EridianNS, diff)

	// Switch: the registrar delegates to Eridian; the zone's records move
	// to the hosted domain (provider kind eridian).
	ep := c.providerZones(dnsState.eridian.ID, hostedName, zone)
	l.delegate(zone, "ns1.nsflow.test", "ns2.nsflow.test")
	c.editZone(z.ID, func(r *apiv1.ZoneRouteRequest) { r.DNS.ProviderID = ep.ID })
	var del apiv1.DNSDelegation
	c.owner.must("POST", "/api/v1/dns/domains/"+md.ID+"/delegation/check", nil, &del)
	var zs apiv1.ZoneDNSStatus
	kept := 0
	moved := waitFor(2*time.Minute, func() bool {
		zs = zoneSync()
		kept = 0
		for _, r := range zs.Records {
			if r.Role == apiv1.ZoneDNSRoleStale && strings.Contains(r.Reason, "previous DNS provider") {
				kept++
			}
		}
		return zs.InSync > 0 && zs.Errors == 0 && zs.Conflicts == 0 && kept > 0
	})
	state := ""
	if del.Check != nil {
		state = string(del.Check.State)
	}
	cdn := values(mustAsk(dnsState.ns1.listen, "cdn."+zone, dns.TypeA), dns.TypeA)
	check("19.52", "switch: delegation check ok; zone records now in the hosted domain and answered there; those at the provider kept until removed",
		state == string(apiv1.DelegationOK) && moved && len(cdn) > 0 && slices.Equal(cfRecords(l, zone), atProvider),
		"delegation %s; zone in sync %d, kept at provider %d, errors %d; ns1 answers cdn %v; provider records unchanged %t", state, zs.InSync, kept, zs.Errors, cdn,
		slices.Equal(cfRecords(l, zone), atProvider))

	// Move back: the registrar points at the provider again; the zone's
	// records return to the provider, which still has them. The records
	// Eridian wrote into the hosted domain are now the ones kept at the
	// previous provider until removed (contract 11.1), which the operator
	// does once the zone is in sync at the provider.
	l.delegate(zone, "ns1.cfmock.test", "ns2.cfmock.test")
	c.editZone(z.ID, func(r *apiv1.ZoneRouteRequest) { r.DNS.ProviderID = cf.ID })
	keptBack := 0
	back := waitFor(2*time.Minute, func() bool {
		zs = zoneSync()
		keptBack = 0
		for _, r := range zs.Records {
			if r.Role == apiv1.ZoneDNSRoleStale && strings.Contains(r.Reason, "previous DNS provider") {
				keptBack++
			}
		}
		return zs.InSync > 0 && zs.InSync+keptBack == len(zs.Records) && zs.Errors == 0
	})
	var rm apiv1.ZoneDNSStatus
	code, body := c.owner.call("POST", "/api/v1/zones/"+z.ID+"/dns/sync?remove_previous=true", 0, nil, &rm)
	cleaned := waitFor(time.Minute, func() bool {
		zs = zoneSync()
		return zs.InSync > 0 && zs.InSync == len(zs.Records)
	})
	var left apiv1.DNSRecordList
	c.owner.must("GET", "/api/v1/dns/domains/"+md.ID+"/records", nil, &left)
	zoneOwned := 0
	for _, s := range left.Items {
		if s.Owner == apiv1.OwnerZone {
			zoneOwned++
		}
	}
	c.owner.must("POST", "/api/v1/dns/domains/"+md.ID+"/delegation/check", nil, &del)
	state = ""
	if del.Check != nil {
		state = string(del.Check.State)
	}
	now := cfRecords(l, zone)
	check("19.53", "move back: zone records at the provider again, unchanged; the copies in the hosted domain kept until removed, then removed; delegation no longer ok for Eridian",
		back && keptBack > 0 && code == 200 && cleaned && zoneOwned == 0 && slices.Equal(now, atProvider) && state != string(apiv1.DelegationOK),
		"back in sync with %d kept in the hosted domain; remove_previous %d %.100s; then in sync %d of %d, zone sets left in the hosted domain %d; provider records same %t (%d records, %d writes during the move); delegation %s",
		keptBack, code, body, zs.InSync, len(zs.Records), zoneOwned, slices.Equal(now, atProvider), len(now), cfWrites(l)-writes, state)
}

// providerZones sets the zones of DNS provider id.
func (c *cluster) providerZones(id string, zones ...string) apiv1.DNSProvider {
	var p apiv1.DNSProvider
	c.owner.must("GET", "/api/v1/dns-providers/"+id, nil, &p)
	var req apiv1.DNSProviderRequest
	b, _ := json.Marshal(p)
	must(json.Unmarshal(b, &req))
	req.Schema, req.Zones = apiv1.SchemaDNSProviderRequest, zones
	c.owner.mustRev("PUT", "/api/v1/dns-providers/"+id, p.Revision, req, &p)
	return p
}

// editZone changes a zone route through PUT.
func (c *cluster) editZone(id string, f func(*apiv1.ZoneRouteRequest)) {
	var z apiv1.ZoneRoute
	c.owner.must("GET", "/api/v1/zones/"+id, nil, &z)
	var req apiv1.ZoneRouteRequest
	b, _ := json.Marshal(z)
	must(json.Unmarshal(b, &req))
	req.Schema = apiv1.SchemaZoneRouteRequest
	f(&req)
	c.owner.mustRev("PUT", "/api/v1/zones/"+id, z.Revision, req, nil)
	c.changed()
}

// siteService is a new HTTP service of the web share (a zone route needs
// a service of its own per site).
func (c *cluster) siteService(name, domain string) apiv1.Service {
	return c.service(apiv1.ServiceRequest{Name: name, Domains: []string{domain}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		IndexDocument: "index.html", Origin: apiv1.ServiceOrigin{ShareID: c.share}})
}

// ---- 19p: controller-dialed nameserver, 1.2.1 server ----

func (c *cluster) dnsPrivate(oldBin string) {
	var enr struct {
		CAPin string `json:"ca_pin"`
	}
	c.owner.must("GET", "/api/v1/reach/enrollments", nil, &enr)
	n := &node{proc: proc{name: "private-ns-01", cfg: filepath.Join(c.dir, "private-ns-01.json")}, site: "SFO", http: c.nextAddr(), https: c.nextAddr(), extra: true}
	ctlListen := c.nextAddr()
	writeJSON(n.cfg, map[string]any{"schema": "eridian.config/v1", "data_dir": n.data(c), "log": map[string]string{"level": "info"}, "shutdown_timeout": "5s",
		"roles": []string{"lookup"}, "lookup": map[string]any{"listen": n.http, "tls_listen": n.https},
		"control_listener": map[string]any{"listen": ctlListen, "controller_ca": enr.CAPin}})
	c.nodes, c.byName[n.name] = append(c.nodes, n), n
	c.start(&n.proc)
	var re apiv1.ReachEnrollment
	c.owner.must("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: ctlListen, Name: n.name}, &re)
	c.until(60*time.Second, "the controller to enroll the private server over its own connection", func() bool {
		c.owner.must("GET", "/api/v1/reach/enrollments/"+re.ID, nil, &re)
		return re.State == apiv1.ReachEnrollEnrolled
	})
	n.id = re.NodeID
	var ni apiv1.NodeIdentity
	c.owner.must("GET", "/api/v1/nodes/"+n.id, nil, &ni)
	c.nodeOp(n, "approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint})
	c.nodeOp(n, "assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: c.sites["SFO"].ID, GroupIDs: []string{}})
	s := c.enableNS(n, "ns3.nsflow.test", "127.0.1.13")
	c.until(120*time.Second, "the private nameserver to listen", func() bool { return c.listening(s) })
	d := c.domain(dnsState.dom.ID)
	var req apiv1.DNSDomainRequest
	b, _ := json.Marshal(d)
	must(json.Unmarshal(b, &req))
	req.Schema, req.NameserverNodeIDs = apiv1.SchemaDNSDomainRequest, append(slices.Clone(d.NameserverNodeIDs), n.id)
	c.owner.mustRev("PUT", "/api/v1/dns/domains/"+d.ID, d.Revision, req, &dnsState.dom)
	dnsState.ns3 = s
	var ok bool
	var ev string
	want := values(mustAsk(dnsState.ns1.listen, "www."+hostedName, dns.TypeA), dns.TypeA)
	waitFor(60*time.Second, func() bool {
		ok, ev = serves([]*nsNode{s}, "www."+hostedName, dns.TypeA, c.domain(d.ID).Serial, want...)
		return ok
	})
	cfg, _ := os.ReadFile(n.cfg)
	// The server has no controller URL at all: every control exchange,
	// the zone content download included, runs over connections the
	// controller opened to its control listener.
	dialed := !strings.Contains(string(cfg), "controller_url") && re.State == apiv1.ReachEnrollEnrolled
	res := c.applyDNS(&dnsState.dom, "flow 19: private server", upsert("www", apiv1.RecordA, 60, "192.0.2.14"))
	var ok2 bool
	var ev2 string
	waitFor(60*time.Second, func() bool {
		ok2, ev2 = serves(nss(), "www."+hostedName, dns.TypeA, res.Serial, "192.0.2.14")
		return ok2
	})
	check("19.60", "a server the controller dials (no controller_url; private controller never dialed) fetches the zone and serves changes", ok && ok2 && dialed,
		"no controller_url, enrolled by reach enrollment %s: %t; first %s; after a change %s", re.ID, dialed, ev, ev2)

	if oldBin == "" {
		skip("19.61", "a 1.2.1 server in the same fleet", "needs -old-node")
		return
	}
	old := c.configure("sfo-lookup-old", "SFO", false)
	old.bin, old.extra = oldBin, true
	c.join(old)
	oldZone := func(host string) {
		var z apiv1.ZoneRoute
		sv := c.siteService(strings.SplitN(host, ".", 2)[0], "www."+host)
		c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: c.sites["SFO"].ID,
			Hostname: host, EdgeDomain: "e." + host, LookupNodeIDs: []string{old.id}, Strategy: apiv1.StrategyWeightedRoundRobin}, &z)
		c.changed()
	}
	oldZone("old1.cdn.flow.test")
	c.until(120*time.Second, "the 1.2.1 lookup to answer", func() bool { return c.fetch(old, "old1.cdn.flow.test", "/index.html").ok() })
	v := c.nameserver(old)
	req.NameserverNodeIDs = append(slices.Clone(dnsState.dom.NameserverNodeIDs), old.id)
	code, body := c.owner.call("PUT", "/api/v1/dns/domains/"+d.ID, c.domain(d.ID).Revision, req, nil)
	check("19.61", "a 1.2.1 server cannot be chosen as a nameserver", !v.Supported && code >= 400 && code < 500 && strings.Contains(body, "unsupported"),
		"listed supported=%t version %s; assigning it: %d %.200s", v.Supported, v.Version, code, body)

	revBefore := snapRevision(c.snapshotFile(old))
	scode, sbody := c.agentSettings(old, "", map[string]any{apiv1.NodeKeyNameserverEnabled: true, apiv1.NodeKeyNameserverPublicName: "ns9.nsflow.test"})
	c.applyDNS(&dnsState.dom, "flow 19: with an old server", upsert("old-check", apiv1.RecordA, 60, "192.0.2.15"))
	oldZone("old2.cdn.flow.test") // a snapshot change the old server must take
	took := waitFor(60*time.Second, func() bool { return c.fetch(old, "old2.cdn.flow.test", "/index.html").ok() })
	h := c.fetch(old, "old1.cdn.flow.test", "/index.html")
	lg, _ := os.ReadFile(filepath.Join(c.dir, old.name+".log"))
	var bad []string
	for _, l := range strings.Split(string(lg), "\n") {
		ll := strings.ToLower(l)
		if strings.Contains(ll, "snapshot") && (strings.Contains(ll, "reject") || strings.Contains(ll, "refus") || strings.Contains(ll, "invalid") || strings.Contains(ll, "unknown")) {
			bad = append(bad, l)
		}
	}
	check("19.62", "the 1.2.1 server is unaffected: with nameserver settings set for it, it keeps taking snapshots and answering lookups",
		took && h.ok() && len(bad) == 0, "settings write %d %.120s; snapshot revision %d -> %d, new zone served %t; lookup %s; snapshot refusals in its log %d %.200s",
		scode, sbody, revBefore, snapRevision(c.snapshotFile(old)), took, h, len(bad), strings.Join(bad, " | "))
}

func snapRevision(path string) int {
	b, _ := os.ReadFile(path)
	m := revisionRe.FindSubmatch(b)
	if m == nil {
		return 0
	}
	var n int
	fmt.Sscan(string(m[1]), &n)
	return n
}

// ---- 19s: resolver abuse, amplification, record injection, secrets ----

func (c *cluster) dnsSecurity() {
	at := dnsState.ns1.listen
	t := &tally{}
	r, err := ask53(at, "udp", "www.example.com", dns.TypeA, func(m *dns.Msg) { m.RecursionDesired = true })
	t.want(err == nil && r.Rcode == dns.RcodeRefused && !r.RecursionAvailable && len(r.Answer) == 0, "outside name: %s", short(r, err))
	r, err = ask53(at, "udp", "www."+hostedName, dns.TypeA, func(m *dns.Msg) { m.RecursionDesired = true })
	t.want(err == nil && r.Authoritative && !r.RecursionAvailable, "recursion desired: %s", short(r, err))
	r, err = ask53(at, "tcp", hostedName, dns.TypeAXFR)
	t.want(err == nil && (r.Rcode == dns.RcodeRefused || r.Rcode == dns.RcodeNotImplemented) && len(r.Answer) == 0, "AXFR: %s", short(r, err))
	r, err = ask53(at, "udp", hostedName, dns.TypeANY)
	t.want(err == nil && len(r.Answer) <= 1, "ANY: %s", short(r, err))
	check("19.80", "no open resolver: names outside REFUSED, never recursion, no zone transfer, minimal ANY", t.ok(), "%s", t)

	// Amplification: a large TXT set answered over UDP stays within the
	// EDNS cap with TC set, whatever buffer the query offers.
	var big []string
	for i := range 20 {
		big = append(big, fmt.Sprintf("%02d-%s", i, strings.Repeat("x", 240)))
	}
	c.applyDNS(&dnsState.dom, "flow 19: large set", upsert("big", apiv1.RecordTXT, 60, big...))
	time.Sleep(3 * time.Second)
	q := new(dns.Msg)
	q.SetQuestion("big."+hostedName+".", dns.TypeTXT)
	q.SetEdns0(65000, false)
	qb, _ := q.Pack()
	conn, err := net.Dial("udp", at)
	must(err)
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	conn.Write(qb)
	buf := make([]byte, 65535)
	nr, rerr := conn.Read(buf)
	conn.Close()
	var ur dns.Msg
	uerr := ur.Unpack(buf[:max(nr, 0)])
	tr, _ := ask53(at, "tcp", "big."+hostedName, dns.TypeTXT)
	check("19.81", "amplification bounded: a UDP answer too large for the 1232-byte cap is TC with no records, whatever buffer the query offers; TCP has the whole set",
		rerr == nil && uerr == nil && nr <= 1232 && ur.Truncated && len(ur.Answer) == 0 && nr <= 2*len(qb) && len(values(tr, dns.TypeTXT)) == 20,
		"query %d bytes, UDP answer %d bytes (x%.1f), tc=%t, %d records; TCP answer %d values", len(qb), nr, float64(nr)/float64(len(qb)), ur.Truncated, len(ur.Answer),
		len(values(tr, dns.TypeTXT)))

	// Record injection: TXT text that looks like zone file syntax stays
	// data in answers, the export and a re-import.
	evil := `a "quoted" ; $INCLUDE /etc/passwd \ end` + "\t$ORIGIN evil.example."
	c.applyDNS(&dnsState.dom, "flow 19: injection", upsert("inject", apiv1.RecordTXT, 60, evil))
	time.Sleep(3 * time.Second)
	got := values(mustAsk(at, "inject."+hostedName, dns.TypeTXT), dns.TypeTXT)
	req, _ := http.NewRequest("GET", c.api+"/api/v1/dns/domains/"+dnsState.dom.ID+"/zonefile", nil)
	res, err := c.owner.hc.Do(req)
	must(err)
	zf, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var pv apiv1.DNSChangePreview
	c.owner.must("POST", "/api/v1/dns/domains/"+dnsState.dom.ID+"/import", apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportZoneFile,
		Content: string(zf)}, &pv)
	changed := 0
	if pv.ChangeSet != nil && len(pv.ChangeSet.Changes) > 0 {
		var pp apiv1.DNSChangePreview
		c.owner.must("POST", "/api/v1/dns/domains/"+dnsState.dom.ID+"/changes/preview", *pv.ChangeSet, &pp)
		for _, it := range pp.Items {
			if it.Action != apiv1.DNSUnchanged {
				changed++
			}
		}
	}
	line := ""
	for _, l := range strings.Split(string(zf), "\n") {
		if strings.HasPrefix(l, "inject") {
			line = l
		}
	}
	check("19.82", "TXT text with zone file syntax is data: answered as written, escaped in the export, re-import changes nothing",
		len(got) == 1 && got[0] == evil && !strings.Contains(string(zf), "\n$INCLUDE") && !strings.Contains(string(zf), "\n$ORIGIN evil") && changed == 0 && len(pv.Problems) == 0,
		"answer %q; export line %q; re-import %d changed, problems %v", got, line, changed, pv.Problems)

	// Bad names and values through the API are refused.
	bad := 0
	var codes []int
	for _, ch := range []apiv1.DNSChange{upsert("a\nb", apiv1.RecordA, 60, "192.0.2.1"), upsert("x", apiv1.RecordCNAME, 60, "evil.example.\n$INCLUDE /etc"),
		upsert("y", apiv1.RecordTXT, 60, "line\nbreak"), upsert("@", apiv1.RecordNS, 60, "ns.evil.example"), upsert("short", apiv1.RecordA, 10, "192.0.2.66"),
		upsert("z", apiv1.RecordA, 60, "999.0.0.1"), upsert("*.*", apiv1.RecordA, 60, "192.0.2.1")} {
		d := c.domain(dnsState.dom.ID)
		code, _ := c.owner.call("POST", "/api/v1/dns/domains/"+d.ID+"/changes", 0, apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
			Changes: []apiv1.DNSChange{ch}}, nil)
		codes = append(codes, code)
		if code >= 400 && code < 500 {
			bad++
		}
	}
	check("19.83", "names and values with line breaks, apex NS, a TTL below 30, bad addresses and nested wildcards are refused", bad == 7, "status codes %v", codes)

	found, files := c.searchFiles()
	var dnsLeaks []string
	for _, f := range found {
		if f == "API credential in mcp.credential" { // the client's own file (mode 600)
			continue
		}
		if strings.HasPrefix(f, "API credential") || strings.HasPrefix(f, "Cloudflare token") || strings.HasPrefix(f, "MCP confirmation") {
			dnsLeaks = append(dnsLeaks, f)
		}
	}
	secrets.mu.Lock()
	leaks := slices.Clone(secrets.leaks)
	secrets.mu.Unlock()
	check("19.84", "no API credential, provider token or confirmation code in any file of the cluster or any answer", len(dnsLeaks) == 0 && len(leaks) == 0,
		"%d files searched; found %v; answers %v", files, dnsLeaks, leaks)
}

// ---- 19l: a query flood on a small server ----

func (c *cluster) dnsLoad() {
	s := dnsState.ns1
	n, lk := s.n, c.byName["sfo-lookup-01"]
	// A small server: two CPUs for the process.
	n.stop()
	n.env = []string{"GOMAXPROCS=2"}
	c.start(&n.proc)
	c.until(60*time.Second, n.name+" to serve again", func() bool {
		ok, _ := serves([]*nsNode{s}, "www."+hostedName, dns.TypeA, 0, values(mustAsk(dnsState.ns2.listen, "www."+hostedName, dns.TypeA), dns.TypeA)...)
		return ok && ask(n, "", "www.flow.test", "/index.html").status == 200
	})
	time.Sleep(5 * time.Second)
	base := rss(&n.proc)

	type sample struct {
		d   time.Duration
		bad string
	}
	var mu sync.Mutex
	var web, look, legit []sample
	stop := make(chan struct{})
	var wg sync.WaitGroup
	measure := func(into *[]sample, f func() string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				t0 := time.Now()
				bad := f()
				mu.Lock()
				*into = append(*into, sample{time.Since(t0), bad})
				mu.Unlock()
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	measure(&web, func() string {
		if r := ask(n, "", "www.flow.test", "/index.html"); r.status != 200 {
			return r.String()
		}
		return ""
	})
	measure(&look, func() string {
		if h := c.fetch(lk, webHost, "/index.html"); !h.ok() {
			return h.String()
		}
		return ""
	})
	// The legitimate client behaves like a stub resolver: UDP, and over TCP
	// when the UDP query times out (a flood beyond capacity drops datagrams
	// in the kernel's socket queue before any rate limit can tell them
	// apart; TCP is never rate limited).
	var udpLost atomic.Int64
	measure(&legit, func() string {
		r, err := ask53(s.listen, "udp", "www."+hostedName, dns.TypeA)
		if err != nil || r.Rcode != dns.RcodeSuccess || len(r.Answer) == 0 {
			udpLost.Add(1)
			r, err = ask53(s.listen, "tcp", "www."+hostedName, dns.TypeA)
		}
		if err != nil || r.Rcode != dns.RcodeSuccess || len(r.Answer) == 0 {
			return short(r, err)
		}
		return ""
	})
	time.Sleep(5 * time.Second) // baseline under no flood
	mu.Lock()
	nWeb, nLook, nLegit := len(web), len(look), len(legit)
	mu.Unlock()

	// The flood: 16 UDP senders from 127.0.9.0/24 (another network than the
	// legitimate client) without waiting for answers, and 320 TCP clients
	// from 127.0.8.0/24 pipelining 100 queries each, then holding the
	// connection.
	var sent, answered, tcpq atomic.Int64
	quit := make(chan struct{})
	var fw sync.WaitGroup
	peak := base
	var peakMu sync.Mutex
	fw.Add(1)
	go func() {
		defer fw.Done()
		for {
			select {
			case <-quit:
				return
			case <-time.After(500 * time.Millisecond):
				if v := rss(&n.proc); v > 0 {
					peakMu.Lock()
					peak = max(peak, v)
					peakMu.Unlock()
				}
			}
		}
	}()
	qnames := []string{"www." + hostedName, hostedName, "nope-%d." + hostedName, "big." + hostedName, "x%d.example.com"}
	qtypes := []uint16{dns.TypeA, dns.TypeANY, dns.TypeTXT, dns.TypeMX, dns.TypeAAAA}
	for i := range 16 {
		fw.Add(2)
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 9, byte(i+1))})
		must(err)
		to, _ := net.ResolveUDPAddr("udp", s.listen)
		go func() {
			defer fw.Done()
			buf := make([]byte, 2048)
			for {
				pc.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := pc.Read(buf); err == nil {
					answered.Add(1)
				}
				select {
				case <-quit:
					return
				default:
				}
			}
		}()
		go func() {
			defer fw.Done()
			defer pc.Close()
			for k := 0; ; k++ {
				select {
				case <-quit:
					return
				default:
				}
				name := qnames[k%len(qnames)]
				if strings.Contains(name, "%d") {
					name = fmt.Sprintf(name, rand.IntN(1<<30))
				}
				m := new(dns.Msg)
				m.SetQuestion(dns.Fqdn(name), qtypes[k%len(qtypes)])
				m.SetEdns0(4096, true)
				b, _ := m.Pack()
				pc.WriteToUDP(b, to)
				sent.Add(1)
			}
		}()
	}
	for i := range 320 {
		fw.Add(1)
		go func() {
			defer fw.Done()
			d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 8, byte(i%250+1))}, Timeout: 3 * time.Second}
			conn, err := d.Dial("tcp", s.listen)
			if err != nil {
				return
			}
			defer conn.Close()
			dc := &dns.Conn{Conn: conn}
			for k := range 100 {
				m := new(dns.Msg)
				m.SetQuestion(dns.Fqdn(fmt.Sprintf("t%d-%d.%s", i, k, hostedName)), dns.TypeA)
				if dc.WriteMsg(m) != nil {
					return
				}
			}
			conn.SetReadDeadline(time.Now().Add(15 * time.Second))
			for range 100 {
				if _, err := dc.ReadMsg(); err != nil {
					return
				}
				tcpq.Add(1)
			}
			select {
			case <-quit:
			case <-time.After(30 * time.Second):
			}
		}()
	}
	time.Sleep(30 * time.Second)
	close(quit)
	fw.Wait()
	time.Sleep(15 * time.Second)
	after := rss(&n.proc)
	close(stop)
	wg.Wait()

	stat := func(l []sample, from int) (int, int, time.Duration, string) {
		ds := []time.Duration{}
		bad, first := 0, ""
		for _, x := range l[from:] {
			ds = append(ds, x.d)
			if x.bad != "" {
				bad++
				if first == "" {
					first = x.bad
				}
			}
		}
		slices.Sort(ds)
		p99 := time.Duration(0)
		if len(ds) > 0 {
			p99 = ds[len(ds)*99/100]
		}
		return len(ds), bad, p99.Round(time.Millisecond), first
	}
	wn, wb, wp, wf := stat(web, nWeb)
	ln, lb, lp, lf := stat(look, nLook)
	gn, gb, gp, gf := stat(legit, nLegit)
	rep := c.nameserver(n).Report
	var counters apiv1.NameserverCounters
	if rep != nil {
		counters = rep.Counters
	}
	check("19.90", "query flood on an edge with two CPUs: its edge and the lookup keep answering", wb == 0 && lb == 0 && wn > 20 && ln > 20 && wp < 2*time.Second && lp < 2*time.Second,
		"edge %d requests, %d failed, p99 %s %s; lookup %d, %d failed, p99 %s %s", wn, wb, wp, wf, ln, lb, lp, lf)
	check("19.91", "query flood: a client on another network still resolves (rate limit per /24; TCP after a lost UDP query, as resolvers do)", gn > 20 && gb*100 <= gn,
		"%d queries, %d failed, %d UDP tries lost (answered over TCP), p99 %s %s; flood sent %d UDP (%d answered), %d TCP answers; counters %+v", gn, gb, udpLost.Load(), gp, gf,
		sent.Load(), answered.Load(), tcpq.Load(), counters)
	check("19.92", "query flood: memory stays bounded", peak-base < 150*1024 && after-base < 64*1024,
		"RSS before %d MiB, peak %d MiB, 15 s after %d MiB", base/1024, peak/1024, after/1024)

	n.stop()
	n.env = nil
	c.start(&n.proc)
	c.until(60*time.Second, n.name+" back", func() bool { return ask(n, "", "www.flow.test", "/index.html").status == 200 })
}

// ---- 19u: upgrade of a 1.2.1 cluster with Cloudflare-managed zones ----

func (c *cluster) flowDNSUpgrade(newBin string) {
	l := c.dns
	const zone = "cfzone.flow.test"
	for i, name := range []string{"sfo-edge-01", "sfo-edge-02", "sfo-lookup-01", "sfo-lookup-02"} {
		n := c.byName[name]
		ip := fmt.Sprintf("127.0.1.%d", 31+i)
		_, hp, _ := net.SplitHostPort(n.http)
		role := apiv1.ReachRoleLookupHTTP
		if n.edge {
			role = apiv1.ReachRoleEdgeHTTP
		}
		c.setReach(n, apiv1.ReachAddress{Role: role, LAN: n.http, Public: ip + ":" + hp})
	}
	l.cf.SetRecord("manual."+zone, "A", 300, "192.0.2.99")
	l.cf.SetRecord(zone, "MX", 3600, "10 mail."+zone)
	addSecret("Cloudflare token", l.cf.CloudflareToken)
	cd, _ := json.Marshal(l.cf.Credential("cloudflare"))
	var cred apiv1.StoredCredential
	c.owner.must("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "Cloudflare", Data: cd, CredentialReauth: apiv1.CredentialReauth{Password: password}}, &cred)
	var cf apiv1.DNSProvider
	c.owner.must("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cloudflare",
		Kind: apiv1.DNSCloudflare, AuthRef: cred.ID, Zones: []string{zone}}, &cf)
	code, body := c.owner.call("POST", "/api/v1/dns-providers/"+cf.ID+"/test", 0, nil, &cf)
	var zones []apiv1.ZoneRoute
	for _, x := range []struct{ host, edge string }{{"app." + zone, "edge." + zone}, {"media." + zone, "m." + zone}} {
		var z apiv1.ZoneRoute
		sv := c.siteService(strings.SplitN(x.host, ".", 2)[0]+"-cf", "www."+x.host)
		c.owner.must("POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: c.sites["SFO"].ID,
			Hostname: x.host, EdgeDomain: x.edge, LookupNodeIDs: c.lookupIDs(), Strategy: apiv1.StrategyWeightedRoundRobin,
			DNS: &apiv1.ZoneDNS{ProviderID: cf.ID}}, &z)
		zones = append(zones, z)
	}
	c.changed()
	insync := func() (int, int, string) {
		in, all := 0, 0
		var bad []string
		for _, z := range zones {
			var zs apiv1.ZoneDNSStatus
			c.owner.must("GET", "/api/v1/zones/"+z.ID+"/dns", nil, &zs)
			in, all = in+zs.InSync, all+len(zs.Records)
			for _, r := range zs.Records {
				if r.State != apiv1.ZoneDNSInSync {
					bad = append(bad, r.Name+"/"+r.Type+" "+string(r.State)+" "+r.Reason)
				}
			}
		}
		return in, all, strings.Join(bad, "; ")
	}
	var in0, all0 int
	var bad0 string
	synced := waitFor(3*time.Minute, func() bool {
		for _, z := range zones {
			c.owner.call("POST", "/api/v1/zones/"+z.ID+"/dns/sync", 0, nil, nil)
		}
		in0, all0, bad0 = insync()
		return in0 > 0 && in0 == all0
	})
	if !check("19.70", "1.2.1 cluster: Cloudflare-managed zone records written through the stock binary (HTTPS to the mock via a proxy)",
		synced && code == 200 && cfWrites(l) > 0, "provider test %d %.120s; %d writes; records %d; in sync %d of %d %s", code, body, cfWrites(l),
		len(cfRecords(l, zone)), in0, all0, bad0) {
		return
	}
	time.Sleep(20 * time.Second)
	was, writes := cfRecords(l, zone), cfWrites(l)

	c.ctl.stop()
	c.ctl.bin = newBin
	c.start(&c.ctl)
	c.waitController()
	time.Sleep(150 * time.Second) // reconcile passes after the start, DNS service ticks
	in, all, bad := insync()
	now := cfRecords(l, zone)
	check("19.71", "controller upgraded to this build: no DNS record changed, nothing written to Cloudflare, zones still in sync",
		slices.Equal(was, now) && cfWrites(l) == writes && in == all && in > 0,
		"%d records same %t; writes %d -> %d; in sync %d of %d %s", len(now), slices.Equal(was, now), writes, cfWrites(l), in, all, bad)

	for _, n := range c.nodes {
		n.stop()
		n.bin = newBin
		c.start(&n.proc)
	}
	c.until(2*time.Minute, "upgraded servers to report the nameserver feature", func() bool {
		var ls apiv1.DNSNameserverList
		c.owner.must("GET", "/api/v1/dns/nameservers", nil, &ls)
		sup := 0
		for _, s := range ls.Items {
			if s.Supported && !s.Enabled {
				sup++
			}
		}
		return sup == len(c.nodes)
	})
	time.Sleep(60 * time.Second)
	in, all, bad = insync()
	now = cfRecords(l, zone)
	var doms struct {
		Items []apiv1.DNSDomain `json:"items"`
	}
	c.owner.must("GET", "/api/v1/dns/domains", nil, &doms)
	var alerts struct {
		Items []apiv1.Alert `json:"items"`
	}
	c.owner.must("GET", "/api/v1/alerts?state=open&limit=200", nil, &alerts)
	var open []string
	for _, a := range alerts.Items {
		open = append(open, a.Key)
	}
	check("19.72", "servers upgraded too: still no record change or write; every server can be a nameserver, none is one; no DNS domain appears",
		slices.Equal(was, now) && cfWrites(l) == writes && in == all && len(doms.Items) == 0 && !slices.ContainsFunc(open, func(k string) bool { return strings.HasPrefix(k, "dns_") }),
		"records same %t; writes %d -> %d; in sync %d of %d %s; domains %d; open alerts %v", slices.Equal(was, now), writes, cfWrites(l), in, all, bad, len(doms.Items), open)
}
