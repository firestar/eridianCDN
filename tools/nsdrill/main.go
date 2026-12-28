// Command nsdrill turns the nameserver on and checks it inside the real
// systemd package harness (scripts/test-packages/systemd/ns-lib.sh). It
// talks to the controller on 127.0.0.1 and sends DNS queries to the address
// it is given; nothing else. Never shipped.
//
//	nsdrill setup --password <owner password> --ip <address of this host>
//	    joins this host as the single server, turns nameserver.enabled on
//	    with a name and leaves nameserver.listen at its default, hosts
//	    drill.example on it with www A 192.0.2.80
//	nsdrill wait --password <owner password> --listening=true|false
//	    waits until the server reports that state on the default :53
//	nsdrill query --addr <ip:port>
//	    asks for www.drill.example A over UDP and TCP; exit 0 only when both
//	    give the authoritative 192.0.2.80
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

const (
	base   = "http://127.0.0.1:7400"
	email  = "owner@example.invalid"
	domain = "drill.example"
	value  = "192.0.2.80"
)

func main() {
	if len(os.Args) < 2 {
		fail(fmt.Errorf("usage: nsdrill setup|wait|query [flags]"))
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	password := fs.String("password", "", "owner password")
	ip := fs.String("ip", "", "public address of the nameserver (setup)")
	listening := fs.Bool("listening", true, "state to wait for (wait)")
	addr := fs.String("addr", "", "nameserver to ask (query)")
	_ = fs.Parse(os.Args[2:])
	switch os.Args[1] {
	case "setup":
		setup(login(*password), *ip)
	case "wait":
		wait(login(*password), *listening)
	case "query":
		query(*addr)
	default:
		fail(fmt.Errorf("unknown command %q", os.Args[1]))
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "nsdrill:", err)
	os.Exit(1)
}

// ---- controller API ----

type client struct {
	hc   *http.Client
	csrf string
}

func (c *client) call(method, path string, rev uint64, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(apiv1.CSRFHeader, c.csrf)
	if rev > 0 {
		req.Header.Set("If-Match", apiv1.ETag(rev))
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ = io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP %d %s", method, path, res.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *client) must(method, path string, rev uint64, body, out any) {
	if err := c.call(method, path, rev, body, out); err != nil {
		fail(err)
	}
}

// login retries while the controller starts.
func login(password string) *client {
	jar, _ := cookiejar.New(nil)
	c := &client{hc: &http.Client{Jar: jar, Timeout: 20 * time.Second}}
	var s apiv1.Session
	var err error
	for range 60 {
		if err = c.call("POST", "/api/v1/session", 0, apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: password}, &s); err == nil {
			c.csrf = s.CSRFToken
			return c
		}
		time.Sleep(time.Second)
	}
	fail(err)
	return nil
}

func (c *client) server() apiv1.DNSNameserver {
	var l apiv1.DNSNameserverList
	c.must("GET", "/api/v1/dns/nameservers", 0, nil, &l)
	if len(l.Items) != 1 {
		fail(fmt.Errorf("%d servers, want this host only", len(l.Items)))
	}
	return l.Items[0]
}

// ---- setup ----

func setup(c *client, ip string) {
	var w apiv1.SetupWizard
	c.must("PUT", "/api/v1/setup/cluster", 0, apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Nameserver drill"}, &w)
	if !w.LocalNode.Available {
		fail(fmt.Errorf("single-host setup unavailable: %s", w.LocalNode.Reason))
	}
	var j apiv1.SetupJoin
	c.must("POST", "/api/v1/setup/join", w.Revision, apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost, Name: "drill-01"}, &j)
	n := j.Wizard.Node
	if n == nil {
		fail(fmt.Errorf("join: no server in the answer"))
	}
	c.must("POST", "/api/v1/nodes/"+n.ID+"/approve", n.Revision, apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: n.Fingerprint}, nil)

	var reach struct {
		Record struct {
			Revision uint64 `json:"revision"`
		} `json:"record"`
	}
	c.must("GET", "/api/v1/nodes/"+n.ID+"/reach", 0, nil, &reach)
	c.must("PUT", "/api/v1/nodes/"+n.ID+"/reach", reach.Record.Revision, apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, Public: ip + ":53"}}}, nil)
	var set apiv1.NodeAgentSettings
	c.must("GET", "/api/v1/nodes/"+n.ID+"/agent-settings", 0, nil, &set)
	c.must("PUT", "/api/v1/nodes/"+n.ID+"/agent-settings", set.Override.Revision, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings,
		Values: map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`),
			apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.drill-names.example"`)}}, nil)

	for deadline := time.Now().Add(60 * time.Second); !c.server().Supported; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			fail(fmt.Errorf("the server never reported the nameserver feature: %+v", c.server()))
		}
	}
	var d apiv1.DNSDomain
	c.must("POST", "/api/v1/dns/domains", 0, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: domain,
		Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{n.ID}}, &d)
	c.must("POST", "/api/v1/dns/domains/"+d.ID+"/changes", 0, apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
		Changes: []apiv1.DNSChange{{Op: apiv1.DNSUpsert, Name: "www", Type: apiv1.RecordA, TTL: 60, Values: []string{value}}}}, nil)
	fmt.Printf("server %s: nameserver.enabled on, nameserver.listen default (%s), %s hosted on it\n", n.ID, c.server().Listen, domain)
}

// ---- state ----

func wait(c *client, want bool) {
	var s apiv1.DNSNameserver
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
		s = c.server()
		if s.Report != nil && s.Report.Listening == want && s.Enabled && s.Listen == ":53" {
			break
		}
		if time.Now().After(deadline) {
			b, _ := json.Marshal(s)
			fail(fmt.Errorf("not listening=%t on :53 after 90 s: %s", want, b))
		}
	}
	fmt.Printf("server %s reports nameserver.listen %s listening=%t last_error=%q\n", s.Version, s.Listen, s.Report.Listening, s.Report.LastError)
}

// ---- DNS ----

func query(addr string) {
	bad := false
	for _, network := range []string{"udp", "tcp"} {
		var line string
		good := false
		for i := 0; i < 5 && !good; i++ {
			if i > 0 {
				time.Sleep(time.Second)
			}
			m := new(dns.Msg)
			m.SetQuestion("www."+domain+".", dns.TypeA)
			r, _, err := (&dns.Client{Net: network, Timeout: 2 * time.Second}).Exchange(m, addr)
			if err != nil {
				line = err.Error()
				continue
			}
			line = fmt.Sprintf("%s aa=%t %v", dns.RcodeToString[r.Rcode], r.Authoritative, r.Answer)
			if len(r.Answer) == 1 && r.Authoritative {
				a, ok := r.Answer[0].(*dns.A)
				good = ok && a.A.String() == value
			}
		}
		fmt.Printf("%s %s: %s\n", network, addr, line)
		bad = bad || !good
	}
	if bad {
		os.Exit(1)
	}
}
