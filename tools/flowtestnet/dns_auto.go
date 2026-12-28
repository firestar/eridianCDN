//go:build linux

package main

// Flow 19a: automatic nameserver names (docs/dns-contract.md section 22)
// with real servers of their own (auto-ns-01..04, lookup role) answering
// DNS on their sockets: a hosted nameserver domain, a replaced server,
// typed names, a domain at the provider mock, the confirmation and
// permission of the setting, and the refused deletion of the domain.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

const (
	autoHosted   = "auto.flow.test"   // hosted nameserver domain
	autoSite     = "site.flow.test"   // another hosted domain on the same servers
	autoProvider = "autons.flow.test" // nameserver domain at the provider mock
)

// apiErr is the error of an API answer.
func apiErr(body string) (e apiv1.Error) {
	var env struct {
		Error apiv1.Error `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &env)
	return env.Error
}

// nameserverDomain sets dns.nameserver_domain as cl ("": off); query is
// ?confirm_nameserver=true or empty.
func (c *cluster) nameserverDomain(cl *client, id, query string) (int, string) {
	if id == "" {
		return c.clusterSetting(cl, apiv1.SettingDNSNameserverDomain, nil, query)
	}
	return c.clusterSetting(cl, apiv1.SettingDNSNameserverDomain, id, query)
}

// clusterSetting stores the cluster settings with key set to v (nil:
// unset) and every other key as it is, as cl.
func (c *cluster) clusterSetting(cl *client, key string, v any, query string) (int, string) {
	var cur apiv1.Settings
	c.owner.must("GET", "/api/v1/settings/cluster", nil, &cur)
	vals := map[string]json.RawMessage{}
	for k, v := range cur.Current.Values {
		vals[k] = v
	}
	delete(vals, key)
	if v != nil {
		vals[key], _ = json.Marshal(v)
	}
	return cl.call("PUT", "/api/v1/settings/cluster"+query, cur.Current.Revision, apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument,
		Scope: apiv1.SettingsScopeCluster, Values: vals, Note: "flow 19a"}, nil)
}

// chosenDomain is the stored dns.nameserver_domain.
func (c *cluster) chosenDomain() (id string) {
	var cur apiv1.Settings
	c.owner.must("GET", "/api/v1/settings/cluster", nil, &cur)
	_ = json.Unmarshal(cur.Current.Values[apiv1.SettingDNSNameserverDomain], &id)
	return id
}

// named is one server's name as the controller lists it.
func named(v apiv1.DNSNameserver) string {
	return fmt.Sprintf("%s %q %s #%d %s", v.NodeName, v.PublicName, v.PublicNameSource, v.Number, v.RecordState)
}

// waitNamed waits until s has the name, source, number and record state.
func (c *cluster) waitNamed(s *nsNode, name string, src apiv1.NameserverNameSource, number int, st apiv1.NameserverRecordState) (bool, string) {
	var v apiv1.DNSNameserver
	t0 := time.Now()
	ok := waitFor(90*time.Second, func() bool {
		v = c.nameserver(s.n)
		return v.PublicName == name && v.PublicNameSource == src && v.Number == number && v.RecordState == st
	})
	s.name = v.PublicName
	return ok, fmt.Sprintf("%s after %s", named(v), time.Since(t0).Round(100*time.Millisecond))
}

// snapshotName is nameserver.public_name in the snapshot the server has on
// disk ("-": no snapshot or no nameserver in it).
func (c *cluster) snapshotName(n *node) string {
	b, err := os.ReadFile(c.snapshotFile(n))
	if err != nil {
		return "-"
	}
	var find func(v any) (string, bool)
	find = func(v any) (string, bool) {
		m, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		if ns, ok := m["nameserver"].(map[string]any); ok {
			name, _ := ns["public_name"].(string)
			return name, true
		}
		for _, x := range m {
			if name, ok := find(x); ok {
				return name, true
			}
		}
		return "", false
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return "-"
	}
	if name, ok := find(v); ok {
		return name
	}
	return "-"
}

// answers waits until every server gives want for name/qtype over UDP and
// TCP (want empty: NXDOMAIN or no data), whatever the serial is.
func answers(ss []*nsNode, name string, qtype uint16, want ...string) (bool, string) {
	slices.Sort(want)
	var ev []string
	ok := waitFor(60*time.Second, func() bool {
		ev = nil
		good := true
		for _, s := range ss {
			for _, network := range []string{"udp", "tcp"} {
				r, err := ask53(s.listen, network, name, qtype)
				got := values(r, qtype)
				rc := "error"
				if err == nil {
					rc = dns.RcodeToString[r.Rcode]
				}
				good = good && err == nil && r.Authoritative && slices.Equal(got, want) && (len(want) == 0 || r.Rcode == dns.RcodeSuccess)
				ev = append(ev, fmt.Sprintf("%s/%s %s %v", s.n.name, network, rc, got))
			}
		}
		return good
	})
	return ok, fmt.Sprintf("%s %s: %s", name, dns.TypeToString[qtype], strings.Join(ev, ", "))
}

// all joins several (ok, evidence) results.
type all struct {
	bad bool
	ev  []string
}

func (a *all) add(ok bool, ev string) {
	a.bad = a.bad || !ok
	if !ok {
		ev = "NOT OK: " + ev
	}
	a.ev = append(a.ev, ev)
}

func (a *all) check(id, name string) bool {
	return check(id, name, !a.bad, "%s", strings.Join(a.ev, "; "))
}

// domainServers makes ss the nameservers of domain id.
func (c *cluster) domainServers(id string, ss ...*nsNode) {
	d := c.domain(id)
	var req apiv1.DNSDomainRequest
	b, _ := json.Marshal(d)
	must(json.Unmarshal(b, &req))
	req.Schema, req.NameserverNodeIDs = apiv1.SchemaDNSDomainRequest, nil
	for _, s := range ss {
		req.NameserverNodeIDs = append(req.NameserverNodeIDs, s.n.id)
	}
	c.owner.mustRev("PUT", "/api/v1/dns/domains/"+id, d.Revision, req, nil)
}

// cfAt are the mock's records at name.
func cfAt(l *dnsLab, zone, name string) []string {
	return slices.DeleteFunc(cfRecords(l, zone), func(r string) bool { return !strings.Contains(r, " "+name+" ") })
}

func (c *cluster) dnsAutoNames() {
	l := c.dns
	server := func(i int) *node {
		n := c.configure(fmt.Sprintf("auto-ns-%02d", i), "SFO", false)
		n.extra = true
		c.join(n)
		return n
	}
	n1, n2, n3, n4 := server(1), server(2), server(3), server(4)
	const ip1, ip2, ip3, ip4, ip1b = "127.0.1.41", "127.0.1.42", "127.0.1.43", "127.0.1.44", "127.0.1.45"
	auto := func(i int, domain string) string { return fmt.Sprintf("ns%d.%s", i, domain) }
	const confirm = "?confirm_nameserver=true"

	// ---- a: hosted nameserver domain ----

	a1, a2 := c.enableNS(n1, "", ip1), c.enableNS(n2, "", ip2)
	c.until(120*time.Second, "the servers without a name to listen", func() bool { return c.listening(a1) && c.listening(a2) })
	var dom, site, prov apiv1.DNSDomain
	hosted := func(name string, d *apiv1.DNSDomain, ss ...*nsNode) {
		req := apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name, Backend: apiv1.DNSBackendEridian}
		for _, s := range ss {
			req.NameserverNodeIDs = append(req.NameserverNodeIDs, s.n.id)
		}
		c.owner.must("POST", "/api/v1/dns/domains", req, d)
	}
	hosted(autoHosted, &dom)
	before := named(c.nameserver(n1)) + ", " + named(c.nameserver(n2))
	nameless := c.nameserver(n1).PublicName == "" && c.nameserver(n2).PublicName == ""
	code, body := c.nameserverDomain(c.owner, dom.ID, "")
	var r all
	r.add(nameless && code == 200, fmt.Sprintf("before: %s; setting the first domain (no confirmation) %d %.120s", before, code, errOnly(code, body)))
	r.add(c.waitNamed(a1, auto(1, autoHosted), apiv1.NameSourceAuto, 1, apiv1.NSRecordPending))
	r.add(c.waitNamed(a2, auto(2, autoHosted), apiv1.NameSourceAuto, 2, apiv1.NSRecordPending))
	c.domainServers(dom.ID, a1, a2)
	hosted(autoSite, &site, a1, a2)
	r.add(c.waitNamed(a1, auto(1, autoHosted), apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync))
	r.add(c.waitNamed(a2, auto(2, autoHosted), apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync))
	snap := waitFor(60*time.Second, func() bool {
		return c.snapshotName(n1) == a1.name && c.snapshotName(n2) == a2.name
	})
	r.add(snap, fmt.Sprintf("snapshots on the servers' disks: %s %q, %s %q", n1.name, c.snapshotName(n1), n2.name, c.snapshotName(n2)))
	t1 := c.nameserver(dnsState.ns1.n)
	r.add(t1.PublicName == "ns1.nsflow.test" && t1.Number == 0, "typed name in another domain untouched: "+named(t1))
	r.check("19.a1", "hosted domain chosen: two servers without a typed name get ns1 and ns2, in the list and in their snapshots")

	two := []*nsNode{a1, a2}
	r = all{}
	r.add(answers(two, a1.name, dns.TypeA, ip1))
	r.add(answers(two, a2.name, dns.TypeA, ip2))
	r.add(answers(two, autoHosted, dns.TypeNS, a1.name, a2.name))
	r.add(answers(two, autoSite, dns.TypeNS, a1.name, a2.name))
	r.check("19.a2", "both servers answer ns1 and ns2 with the servers' addresses over UDP and TCP; the apex NS of the domain and of another hosted domain list the automatic names")

	r = all{}
	l.mu.Lock()
	l.hosts[a1.name], l.hosts[a2.name] = ip1, ip2
	l.mu.Unlock()
	l.write()
	l.delegate(autoHosted, a1.name, a2.name)
	var del apiv1.DNSDelegation
	c.owner.must("POST", "/api/v1/dns/domains/"+dom.ID+"/delegation/check", nil, &del)
	state, msg := "", ""
	if del.Check != nil {
		state, msg = string(del.Check.State), del.Check.Message
	}
	r.add(state == string(apiv1.DelegationOK), fmt.Sprintf("delegation check with the automatic names at the parent: %s %s", state, msg))
	var recs apiv1.DNSRecordList
	c.owner.must("GET", "/api/v1/dns/domains/"+dom.ID+"/records?name=ns1", nil, &recs)
	owner := ""
	for _, s := range recs.Items {
		owner += fmt.Sprintf("%s %s %v owner %s", s.Name, s.Type, s.Values, s.Owner)
	}
	d := c.domain(dom.ID)
	code, body = c.owner.call("POST", "/api/v1/dns/domains/"+dom.ID+"/changes", 0, apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
		Changes: []apiv1.DNSChange{upsert("ns1", apiv1.RecordA, 60, "192.0.2.66")}}, nil)
	r.add(len(recs.Items) == 1 && recs.Items[0].Owner == apiv1.OwnerSystem, owner)
	r.add(code == 422, fmt.Sprintf("writing ns1 A through the editor: %d %s", code, apiErr(body).Message))
	r.check("19.a3", "the names' records are system records an edit cannot replace, and a delegation to the names checks ok")

	// ---- b: a server is replaced ----

	// ns1 is asked all the time: replacing ns2 must not touch it.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	asked, lost := 0, 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			asked++
			if x, err := ask53(a1.listen, "udp", auto(1, autoHosted), dns.TypeA); err != nil || !slices.Equal(values(x, dns.TypeA), []string{ip1}) {
				lost++
			}
		}
	}()
	r = all{}
	n2.kill()
	conn := apiv1.Connectivity("") // stale after a minute, offline after five
	lostContact := waitFor(120*time.Second, func() bool { conn = c.connectivity(n2); return conn == apiv1.ConnStale || conn == apiv1.ConnOffline })
	v2 := c.nameserver(n2)
	r.add(lostContact && v2.Number == 2 && v2.PublicName == a2.name, fmt.Sprintf("killed and %s, keeps its number: %s", conn, named(v2)))
	var ni apiv1.NodeIdentity
	c.owner.must("GET", "/api/v1/nodes/"+n2.id, nil, &ni)
	code, body = c.owner.call("POST", "/api/v1/nodes/"+n2.id+"/decommission", ni.Revision, nil, nil)
	r.add(code == 422 && apiErr(body).Details["reason"] == "nameserver_assigned", fmt.Sprintf("decommission without confirmation: %d %s", code, apiErr(body).Details["reason"]))
	c.nodeOp(n2, "decommission"+confirm, nil)
	a3 := c.enableNS(n3, "", ip3)
	r.add(c.waitNamed(a3, auto(2, autoHosted), apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync))
	c.domainServers(dom.ID, a1, a3)
	c.domainServers(site.ID, a1, a3)
	c.until(120*time.Second, n3.name+" to listen", func() bool { return c.listening(a3) })
	pair := []*nsNode{a1, a3}
	r.add(answers(pair, auto(2, autoHosted), dns.TypeA, ip3))
	r.add(answers(pair, auto(1, autoHosted), dns.TypeA, ip1))
	r.add(answers(pair, autoHosted, dns.TypeNS, auto(1, autoHosted), auto(2, autoHosted)))
	r.add(answers(pair, autoSite, dns.TypeNS, auto(1, autoHosted), auto(2, autoHosted)))
	r.add(c.snapshotName(n3) == auto(2, autoHosted), fmt.Sprintf("snapshot of %s %q", n3.name, c.snapshotName(n3)))
	close(stop)
	wg.Wait()
	v1 := c.nameserver(n1)
	r.add(lost == 0 && asked > 20 && v1.Number == 1 && v1.PublicName == auto(1, autoHosted),
		fmt.Sprintf("ns1 asked %d times meanwhile, %d wrong or lost; %s", asked, lost, named(v1)))
	r.check("19.a4", "a dead server decommissioned, a new one takes its number: ns2 moves to the new address, ns1 untouched")

	// ---- c: typed names ----

	r = all{}
	typed := func(s *nsNode, name any) {
		if code, body := c.agentSettings(s.n, "", map[string]any{apiv1.NodeKeyNameserverPublicName: name}); code != 200 {
			must(fmt.Errorf("public name of %s: %d %s", s.n.name, code, body))
		}
	}
	typed(a1, "dns1.nsflow.test")
	r.add(c.waitNamed(a1, "dns1.nsflow.test", apiv1.NameSourceManual, 1, ""))
	r.add(answers(pair, autoHosted, dns.TypeNS, "dns1.nsflow.test", auto(2, autoHosted)))
	r.add(answers(pair, auto(1, autoHosted), dns.TypeA))
	typed(a1, nil)
	r.add(c.waitNamed(a1, auto(1, autoHosted), apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync))
	r.add(answers(pair, autoHosted, dns.TypeNS, auto(1, autoHosted), auto(2, autoHosted)))
	r.add(answers(pair, auto(1, autoHosted), dns.TypeA, ip1))
	r.check("19.a5", "a typed name wins (NS set follows, ns1 no longer published, number kept); clearing it returns to ns1")

	r = all{}
	a4 := c.enableNS(n4, auto(7, autoHosted), ip4)
	r.add(c.waitNamed(a4, auto(7, autoHosted), apiv1.NameSourceManual, 7, apiv1.NSRecordInSync))
	r.add(answers(pair, auto(7, autoHosted), dns.TypeA, ip4))
	typed(a4, nil)
	r.add(c.waitNamed(a4, auto(7, autoHosted), apiv1.NameSourceAuto, 7, apiv1.NSRecordInSync))
	r.check("19.a6", "a typed name ns7.<domain> gives the server number 7, which it keeps when the typed name is cleared")

	// ---- f: the chosen domain cannot be deleted ----

	refuseDelete := func(d apiv1.DNSDomain) (bool, string) {
		code, body := c.owner.call("DELETE", "/api/v1/dns/domains/"+d.ID, c.domain(d.ID).Revision, nil, nil)
		e := apiErr(body)
		return code == 422 && e.Details["reason"] == "nameserver_domain", fmt.Sprintf("DELETE %s: %d reason %s: %s", d.Name, code, e.Details["reason"], e.Message)
	}
	r = all{}
	r.add(refuseDelete(dom))
	r.check("19.a7", "the chosen hosted domain cannot be deleted")

	// ---- e: moving to a domain at a provider: permission, confirmation ----

	addSecret("Cloudflare token", l.cf.CloudflareToken)
	cd, _ := json.Marshal(l.cf.Credential("cloudflare"))
	var cred apiv1.StoredCredential
	c.owner.must("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "Cloudflare for nameserver names", Data: cd, CredentialReauth: apiv1.CredentialReauth{Password: password}}, &cred)
	var cf apiv1.DNSProvider
	c.owner.must("POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "nameserver-names",
		Kind: apiv1.DNSCloudflare, AuthRef: cred.ID, Zones: []string{autoProvider}}, &cf)
	c.owner.must("POST", "/api/v1/dns-providers/"+cf.ID+"/test", nil, &cf)
	c.owner.must("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: autoProvider,
		Backend: apiv1.DNSBackendProvider, ProviderID: cf.ID}, &prov)
	const foreign = "203.0.113.7"
	p1, p2, p7 := auto(1, autoProvider), auto(2, autoProvider), auto(7, autoProvider)
	l.cf.SetRecord(p2, "A", 300, foreign) // someone else's
	l.cf.SetRecord(p7, "A", 300, ip4)     // already right: adopted
	was2, was7 := cfAt(l, autoProvider, p2), cfAt(l, autoProvider, p7)

	var tok apiv1.APICredentialSecret
	c.owner.must("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "flow cluster editor", Permissions: []string{"cluster.read", "cluster.edit"}, ExpiresInDays: 1, Password: password}, &tok)
	addSecret("API credential", tok.Token)
	editor := newClient(c.api)
	editor.bearer = tok.Token
	r = all{}
	for _, q := range []string{"", confirm} {
		code, body = c.nameserverDomain(editor, prov.ID, q)
		e := apiErr(body)
		r.add(code == 403 && e.Code == apiv1.CodePermissionDenied && e.Details["permission"] == "dns.edit" && !strings.Contains(body, n1.name),
			fmt.Sprintf("cluster.edit without dns.edit%s: %d %s %s permission=%s", q, code, e.Code, e.Field, e.Details["permission"]))
	}
	code, body = c.clusterSetting(editor, "cloud.concurrency", 5, "")
	r.add(code == 200, fmt.Sprintf("the same caller changing cloud.concurrency only: %d %s", code, errOnly(code, body)))
	r.add(c.chosenDomain() == dom.ID, "setting still "+autoHosted)
	r.check("19.a8", "changing the setting needs dns.edit besides cluster.edit (403)")

	type rename struct {
		NodeID string `json:"node_id"`
		Name   string `json:"node_name"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	refusal := func(id string, want ...rename) (bool, string, apiv1.Error) {
		code, body := c.nameserverDomain(c.owner, id, "")
		e := apiErr(body)
		var got []rename
		_ = json.Unmarshal([]byte(e.Details["servers"]), &got)
		slices.SortFunc(got, func(a, b rename) int { return strings.Compare(a.Name, b.Name) })
		return code == 422 && e.Details["reason"] == "nameserver_renamed" && e.Field == "confirm_nameserver" && slices.Equal(got, want),
			fmt.Sprintf("%d reason %s field %s servers %s domains %s without nameservers %q", code, e.Details["reason"], e.Field, e.Details["servers"],
				e.Details["domains"], e.Details["domains_without_nameservers"]), e
	}
	r = all{}
	writes := cfWrites(l)
	ok, ev, _ := refusal(prov.ID, rename{n1.id, n1.name, auto(1, autoHosted), p1}, rename{n3.id, n3.name, auto(2, autoHosted), p2},
		rename{n4.id, n4.name, auto(7, autoHosted), p7})
	r.add(ok, "without confirmation: "+ev)
	r.add(c.chosenDomain() == dom.ID && c.nameserver(n1).PublicName == auto(1, autoHosted) && cfWrites(l) == writes, "nothing changed: "+named(c.nameserver(n1)))
	code, body = c.nameserverDomain(c.owner, prov.ID, confirm)
	r.add(code == 200, fmt.Sprintf("with confirm_nameserver=true: %d %s", code, errOnly(code, body)))
	r.add(c.waitNamed(a1, p1, apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync))
	r.add(answers(pair, autoSite, dns.TypeNS, p1, p2))
	r.add(answers(pair, auto(1, autoHosted), dns.TypeA))
	r.add(waitFor(60*time.Second, func() bool { return c.snapshotName(n1) == p1 }), fmt.Sprintf("snapshot of %s %q", n1.name, c.snapshotName(n1)))
	r.check("19.a9", "another domain renames servers: refused with nameserver_renamed and the list of servers, applied with the confirmation; hosted domains list the new names")

	// ---- d: records at the provider ----

	r = all{}
	at1 := cfAt(l, autoProvider, p1)
	r.add(slices.Equal(l.cf.Address(p1, "A"), []string{ip1}), fmt.Sprintf("created at the mock: %v", at1))
	r.add(c.waitNamed(a3, p2, apiv1.NameSourceAuto, 2, apiv1.NSRecordClash))
	v3 := c.nameserver(n3)
	r.add(v3.CanTakeOver && len(v3.RecordFound) == 1 && slices.Equal(v3.RecordFound[0].Values, []string{foreign}), fmt.Sprintf("found %+v can_take_over %t", v3.RecordFound, v3.CanTakeOver))
	r.add(c.waitNamed(a4, p7, apiv1.NameSourceAuto, 7, apiv1.NSRecordInSync))
	r.add(slices.Equal(cfAt(l, autoProvider, p2), was2) && slices.Equal(cfAt(l, autoProvider, p7), was7),
		fmt.Sprintf("records that were there are unchanged: %v %v", cfAt(l, autoProvider, p2), cfAt(l, autoProvider, p7)))
	c.setReach(n1, apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, LAN: a1.listen, Public: ip1b + ":53"})
	t0 := time.Now()
	moved := waitFor(90*time.Second, func() bool { return slices.Equal(l.cf.Address(p1, "A"), []string{ip1b}) })
	r.add(moved, fmt.Sprintf("address of %s changed: mock has %v after %s", n1.name, l.cf.Address(p1, "A"), time.Since(t0).Round(100*time.Millisecond)))
	r.add(refuseDelete(prov))
	r.check("19.a10", "names at a DNS provider: record created and updated with the server's address; a foreign record is a clash and left alone; a matching one adopted; the domain cannot be deleted")

	// The clash lasts: its alert after five minutes (and the provider check
	// that runs every five), the foreign record still as it was.
	r = all{}
	key := apiv1.AlertDNSNameserverClash + ":" + n3.id
	var al *apiv1.Alert
	t0 = time.Now()
	raised := waitFor(8*time.Minute, func() bool { al = c.alert(key); return al != nil && al.State == apiv1.AlertOpen })
	msg = ""
	if al != nil {
		msg = al.Message
	}
	r.add(raised && strings.Contains(msg, p2), fmt.Sprintf("alert dns_nameserver_clash after %s: %q", time.Since(t0).Round(time.Second), msg))
	r.add(slices.Equal(cfAt(l, autoProvider, p2), was2), fmt.Sprintf("foreign record still %v", cfAt(l, autoProvider, p2)))
	var list apiv1.DNSNameserverList
	code, body = c.owner.call("POST", "/api/v1/dns/nameservers/"+n3.id+"/take-over", 0, nil, &list)
	r.add(code == 200 && slices.Equal(l.cf.Address(p2, "A"), []string{ip3}), fmt.Sprintf("take-over: %d %s; mock has %v", code, errOnly(code, body), cfAt(l, autoProvider, p2)))
	r.add(c.waitNamed(a3, p2, apiv1.NameSourceAuto, 2, apiv1.NSRecordInSync))
	resolved := waitFor(3*time.Minute, func() bool { al = c.alert(key); return al != nil && al.State == apiv1.AlertResolved })
	r.add(resolved, fmt.Sprintf("alert resolved %t", resolved))
	r.check("19.a11", "a clash raises its alert after 5 minutes and the foreign record stays until the take-over, which replaces it and resolves the alert")

	// ---- switched off ----

	r = all{}
	ok, ev, e := refusal("", rename{n1.id, n1.name, p1, ""}, rename{n3.id, n3.name, p2, ""}, rename{n4.id, n4.name, p7, ""})
	r.add(ok && strings.Contains(e.Details["domains_without_nameservers"], autoSite), "without confirmation: "+ev)
	code, body = c.nameserverDomain(c.owner, "", confirm)
	r.add(code == 200, fmt.Sprintf("confirmed: %d %s", code, errOnly(code, body)))
	gone := waitFor(90*time.Second, func() bool { return len(cfAt(l, autoProvider, p1)) == 0 && len(cfAt(l, autoProvider, p2)) == 0 })
	r.add(gone, fmt.Sprintf("created and taken-over records removed: %v %v", cfAt(l, autoProvider, p1), cfAt(l, autoProvider, p2)))
	time.Sleep(5 * time.Second)
	r.add(slices.Equal(cfAt(l, autoProvider, p7), was7), fmt.Sprintf("adopted record still there: %v", cfAt(l, autoProvider, p7)))
	r.add(waitFor(60*time.Second, func() bool {
		return c.nameserver(n1).PublicName == "" && c.nameserver(n3).PublicName == "" && c.nameserver(n4).PublicName == "" && c.snapshotName(n1) == ""
	}), fmt.Sprintf("names gone: %s, %s, %s, snapshot of %s %q", named(c.nameserver(n1)), named(c.nameserver(n3)), named(c.nameserver(n4)), n1.name, c.snapshotName(n1)))
	for _, d := range []apiv1.DNSDomain{site, dom, prov} {
		code, body := c.owner.call("DELETE", "/api/v1/dns/domains/"+d.ID, c.domain(d.ID).Revision, nil, nil)
		r.add(code == 204, fmt.Sprintf("DELETE %s %d %s", d.Name, code, errOnly(code, body)))
	}
	r.check("19.a12", "switched off: records Eridian created or took over are removed at the provider, the adopted one stays, servers have no name, the domains can be deleted")

	for _, n := range []*node{n1, n3, n4} {
		n.stop()
		c.nodeOp(n, "decommission"+confirm, nil)
	}
}

// errOnly is body for an answer that is an error.
func errOnly(code int, body string) string {
	if code < 300 {
		return ""
	}
	return body
}

// connectivity is how the controller sees n.
func (c *cluster) connectivity(n *node) apiv1.Connectivity {
	var p apiv1.FleetPage
	c.owner.must("GET", "/api/v1/fleet?limit=100", nil, &p)
	for _, x := range p.Items {
		if x.Node.ID == n.id {
			return x.Health.Connectivity
		}
	}
	return ""
}
