package acmedns_test

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/store"
)

// Record editing for provider domains (card D3, contract v48 section 10)
// against the dnstest mocks of every provider kind.

func (f *fixture) kindProvider(kind apiv1.DNSProviderKind) apiv1.DNSProvider {
	f.t.Helper()
	return f.provider(kind, f.credential(kind, f.dns.Credential(string(kind))).ID)
}

func listCounter(kind apiv1.DNSProviderKind) string {
	return map[apiv1.DNSProviderKind]string{apiv1.DNSCloudflare: "cf.list", apiv1.DNSRoute53: "r53.list", apiv1.DNSAzure: "azure.list",
		apiv1.DNSGoogle: "google.list", apiv1.DNSRFC2136: "rfc2136.axfr"}[kind]
}

func findSet(sets []apiv1.DNSRecordSet, name string, t apiv1.RecordType) *apiv1.DNSRecordSet {
	for i := range sets {
		if sets[i].Name == name && sets[i].Type == t {
			return &sets[i]
		}
	}
	return nil
}

func changeSet(chs ...apiv1.DNSChange) apiv1.DNSChangeSet {
	return apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, Changes: chs}
}

func upsert(name string, t apiv1.RecordType, ttl int, version string, values ...string) apiv1.DNSChange {
	return apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: name, Type: t, TTL: ttl, Values: values, Version: version}
}

func hasWarning(ws []apiv1.DNSWarning, code string) bool {
	return slices.ContainsFunc(ws, func(w apiv1.DNSWarning) bool { return w.Code == code })
}

// secretsIn reports credential material found in s.
func secretsIn(dns *dnstest.Server, s string) []string {
	var found []string
	for _, sec := range []string{dns.CloudflareToken, dns.AWSSecret, dns.AzureSecret, "PRIVATE KEY", base64.StdEncoding.EncodeToString(dns.TSIGSecret),
		string(dns.TSIGSecret)} {
		if strings.Contains(s, sec) {
			found = append(found, sec)
		}
	}
	return found
}

var longTXT = strings.Repeat("k", 300) + ` say "hi" \ done`

func seedZone(d *dnstest.Server) {
	d.SetRecord("www.example.com", "A", 300, "192.0.2.1", "192.0.2.2")
	d.SetRecord("example.com", "MX", 3600, "10 mail.example.com", "20 mx2.example.net")
	d.SetRecord("example.com", "TXT", 300, "v=spf1 -all")
	d.SetRecord("example.com", "CAA", 300, `0 issue "letsencrypt.org"`)
	d.SetRecord("_sip._tcp.example.com", "SRV", 300, "10 5 5060 sip.example.com")
	d.SetRecord("alias.example.com", "CNAME", 300, "www.example.com")
	d.SetRecord("sub.example.com", "NS", 300, "ns1.other.net", "ns2.other.net")
	d.SetRecord("*.wild.example.com", "AAAA", 300, "2001:db8::1")
	d.SetRecord("_dmarc.example.com", "TXT", 300, longTXT)
}

// TestRecordEditing runs every provider kind: a paged listing of every
// type with canonical values and versions, a preview and apply of creates,
// updates, deletes and an unchanged set, a stale version refused, a set
// changed by someone else between reading and writing (refused by the
// provider), a partial failure reported per change, rate limits retried
// and permission errors reported, never with credentials in messages.
func TestRecordEditing(t *testing.T) {
	for _, kind := range apiv1.DNSProviderKinds() {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t)
			p := f.kindProvider(kind)
			ctx := f.ctx
			seedZone(f.dns)
			f.dns.SetPageSize(2)
			var messages []string

			calls := f.dns.Calls(listCounter(kind))
			zr, err := f.svc.ListRecords(ctx, p.ID, "Example.COM", acmedns.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if n := f.dns.Calls(listCounter(kind)) - calls; kind != apiv1.DNSRFC2136 && n < 3 {
				t.Fatalf("%d list pages; want paging", n)
			}
			if zr.Zone != "example.com" || zr.ReadAt.IsZero() {
				t.Fatalf("zone %+v", zr)
			}
			want := map[string][]string{
				"www/A": {"192.0.2.1", "192.0.2.2"}, "@/MX": {"10 mail.example.com", "20 mx2.example.net"}, "@/TXT": {"v=spf1 -all"},
				"@/CAA": {`0 issue "letsencrypt.org"`}, "_sip._tcp/SRV": {"10 5 5060 sip.example.com"}, "alias/CNAME": {"www.example.com"},
				"sub/NS": {"ns1.other.net", "ns2.other.net"}, "*.wild/AAAA": {"2001:db8::1"}, "_dmarc/TXT": {longTXT},
			}
			for key, vals := range want {
				name, typ, _ := strings.Cut(key, "/")
				rs := findSet(zr.Sets, name, apiv1.RecordType(typ))
				if rs == nil || !slices.Equal(rs.Values, vals) || rs.ReadOnly || rs.Version == "" || !rs.Owner.Editable() {
					t.Fatalf("%s: %+v", key, rs)
				}
			}
			if kind != apiv1.DNSCloudflare {
				for _, typ := range []apiv1.RecordType{"NS", "SOA"} {
					if rs := findSet(zr.Sets, "@", typ); rs == nil || !rs.ReadOnly || rs.ReadOnlyReason == "" {
						t.Fatalf("apex %s: %+v", typ, rs)
					}
				}
			}
			if !slices.IsSortedFunc(zr.Sets, func(a, b apiv1.DNSRecordSet) int {
				return strings.Compare(a.Name+" "+string(a.Type), b.Name+" "+string(b.Type))
			}) {
				t.Fatal("sets not sorted")
			}
			ver := func(sets []apiv1.DNSRecordSet, name string, typ apiv1.RecordType) string {
				return findSet(sets, name, typ).Version
			}

			// Preview, then apply.
			cs := changeSet(
				upsert("www", "A", 600, ver(zr.Sets, "www", "A"), "192.0.2.3"),
				upsert("new", "CNAME", 300, "", "target.example.net."),
				upsert("_xmpp._tcp", "SRV", 300, "", "5 0 5222 chat.example.com"),
				upsert("@", "CAA", 300, ver(zr.Sets, "@", "CAA"), `0 issue "letsencrypt.org"`, `0 issuewild ";"`),
				apiv1.DNSChange{Op: apiv1.DNSDelete, Name: "@", Type: "MX", Version: ver(zr.Sets, "@", "MX")},
				upsert("_dmarc", "TXT", 300, ver(zr.Sets, "_dmarc", "TXT"), "v=DMARC1; p=reject"),
				upsert("sub", "NS", 300, ver(zr.Sets, "sub", "NS"), "ns2.other.net", "ns1.other.net"),
				upsert("spare", "TXT", 0, "", `starts "quoted"`),
			)
			pv, err := f.svc.PreviewChanges(ctx, p.ID, "example.com", cs)
			if err != nil || len(pv.Problems) > 0 {
				t.Fatalf("preview: %v %+v", err, pv.Problems)
			}
			actions := []apiv1.DNSChangeAction{"update", "create", "create", "update", "delete", "update", "unchanged", "create"}
			for i, it := range pv.Items {
				if it.Action != actions[i] {
					t.Fatalf("item %d %s/%s: %s, want %s", i, it.Name, it.Type, it.Action, actions[i])
				}
			}
			if !hasWarning(pv.Items[4].Warnings, apiv1.WarnMailRecords) || !hasWarning(pv.Items[5].Warnings, apiv1.WarnMailRecords) {
				t.Fatalf("mail warnings %+v %+v", pv.Items[4].Warnings, pv.Items[5].Warnings)
			}
			spare := pv.Items[7]
			if kind == apiv1.DNSCloudflare {
				if spare.After.TTL != 0 || hasWarning(spare.Warnings, apiv1.WarnLowTTLAtProvider) {
					t.Fatalf("cloudflare automatic TTL %+v", spare)
				}
			} else if spare.After.TTL != apiv1.DefaultDomainTTL || !hasWarning(spare.Warnings, apiv1.WarnLowTTLAtProvider) {
				t.Fatalf("no automatic TTL at %s: %+v", kind, spare)
			}
			res, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", cs)
			if err != nil {
				t.Fatal(err)
			}
			for i, it := range res.Items {
				if it.Error != nil {
					t.Fatalf("item %d: %v", i, it.Error)
				}
				if (it.Action == "create" || it.Action == "update") && (it.After == nil || it.After.Version == "") {
					t.Fatalf("item %d without the new version: %+v", i, it.After)
				}
			}
			check := func(name, typ string, ttl int, vals ...string) {
				t.Helper()
				gotTTL, got := f.dns.Record(name, typ)
				slices.Sort(vals)
				if !slices.Equal(got, vals) || (len(vals) > 0 && ttl >= 0 && gotTTL != ttl) {
					t.Fatalf("%s %s at the provider: %d %q, want %d %q", name, typ, gotTTL, got, ttl, vals)
				}
			}
			check("www.example.com", "A", 600, "192.0.2.3")
			check("new.example.com", "CNAME", 300, "target.example.net")
			check("_xmpp._tcp.example.com", "SRV", 300, "5 0 5222 chat.example.com")
			check("example.com", "CAA", 300, `0 issue "letsencrypt.org"`, `0 issuewild ";"`)
			check("example.com", "MX", 0)
			check("_dmarc.example.com", "TXT", 300, "v=DMARC1; p=reject")
			check("example.com", "TXT", 300, "v=spf1 -all")
			if kind == apiv1.DNSCloudflare {
				check("spare.example.com", "TXT", 1, `starts "quoted"`)
			} else {
				check("spare.example.com", "TXT", apiv1.DefaultDomainTTL, `starts "quoted"`)
			}
			zr2, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if v := ver(zr2.Sets, "www", "A"); v == ver(zr.Sets, "www", "A") || v != res.Items[0].After.Version {
				t.Fatalf("version after write %q (before %q, result %q)", v, ver(zr.Sets, "www", "A"), res.Items[0].After.Version)
			}
			if findSet(zr2.Sets, "spare", "TXT").Values[0] != `starts "quoted"` {
				t.Fatalf("quoted TXT read back %q", findSet(zr2.Sets, "spare", "TXT").Values)
			}

			// A stale version is refused before anything is written.
			f.dns.SetRecord("www.example.com", "A", 600, "192.0.2.99")
			stale := changeSet(upsert("www", "A", 600, ver(zr2.Sets, "www", "A"), "192.0.2.4"))
			pv, _ = f.svc.PreviewChanges(ctx, p.ID, "example.com", stale)
			if len(pv.Problems) != 1 || pv.Problems[0].Field != "changes[0].version" || pv.Problems[0].Code != apiv1.CodeRevisionMismatch {
				t.Fatalf("stale preview %+v", pv.Problems)
			}
			if _, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", stale); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
				t.Fatalf("stale apply: %v", err)
			}
			check("www.example.com", "A", 600, "192.0.2.99")

			// Changed by someone else between the re-read and the write:
			// the provider refuses the conditional write.
			cur, err := f.svc.ReadRecordSet(ctx, p.ID, "example.com", "www.example.com", "A")
			if err != nil || cur == nil {
				t.Fatalf("read set: %v %+v", err, cur)
			}
			f.dns.ConcurrentChange("www.example.com", "A", 600, "198.51.100.7")
			res, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("www", "A", 600, cur.Version, "192.0.2.5")))
			if err != nil || res.Items[0].Error == nil || res.Items[0].Error.Code != apiv1.CodeRevisionMismatch {
				t.Fatalf("concurrent write: %v %+v", err, res.Items)
			}
			messages = append(messages, res.Items[0].Error.Message)
			check("www.example.com", "A", 600, "198.51.100.7")

			// Partial failure: the first change lands, the second finds its
			// set changed, the third is not tried.
			zr3, _ := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
			f.dns.ConcurrentChange("alias.example.com", "CNAME", 300, "elsewhere.example.net")
			res, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(
				upsert("first", "TXT", 300, "", "one"),
				upsert("alias", "CNAME", 300, ver(zr3.Sets, "alias", "CNAME"), "www.example.net"),
				upsert("third", "TXT", 300, "", "three")))
			if err != nil || len(res.Items) != 3 || res.Items[0].Error != nil || res.Items[1].Error == nil ||
				res.Items[1].Error.Code != apiv1.CodeRevisionMismatch || res.Items[2].Error == nil || res.Items[2].Error.Details["reason"] != "aborted" {
				t.Fatalf("partial: %v %+v", err, res.Items)
			}
			check("first.example.com", "TXT", 300, "one")
			check("alias.example.com", "CNAME", 300, "elsewhere.example.net")
			check("third.example.com", "TXT", 0)

			if kind != apiv1.DNSRFC2136 {
				// Rate limits are retried; a provider that keeps refusing is
				// unavailable.
				f.dns.RateLimit(2)
				if _, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{}); err != nil {
					t.Fatalf("after 429: %v", err)
				}
				if n := f.dns.Calls("ratelimited"); n != 2 {
					t.Fatalf("rate limited %d", n)
				}
				f.dns.RateLimit(1000)
				_, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
				if apiv1.CodeOf(err) != apiv1.CodeUnavailable {
					t.Fatalf("rate limited for good: %v", err)
				}
				messages = append(messages, err.Error())
				f.dns.RateLimit(0)
			}

			// Permission errors.
			f.dns.DenyWrites(true)
			res, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("denied", "TXT", 300, "", "x")))
			if err != nil || res.Items[0].Error == nil || res.Items[0].Error.Code != apiv1.CodeFailedPrecondition {
				t.Fatalf("denied: %v %+v", err, res.Items)
			}
			messages = append(messages, res.Items[0].Error.Message)
			f.dns.DenyWrites(false)
			check("denied.example.com", "TXT", 0)

			f.dns.SetFailing(true)
			_, err = f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
			if c := apiv1.CodeOf(err); c != apiv1.CodeUnavailable {
				t.Fatalf("failing provider: %v (%s)", err, c)
			}
			messages = append(messages, err.Error())
			f.dns.SetFailing(false)

			for _, m := range messages {
				if s := secretsIn(f.dns, m); len(s) > 0 {
					t.Fatalf("credential material in %q", m)
				}
			}
		})
	}
}

// TestRecordChecks: the rules of contract 4.1 on provider domains.
func TestRecordChecks(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSRoute53)
	f.dns.SetRecord("www.example.com", "A", 300, "192.0.2.1")
	proxied := true
	pv, err := f.svc.PreviewChanges(f.ctx, p.ID, "example.com", changeSet(
		upsert("www", "A", 300, "", "192.0.2.2"),
		upsert("www.example.com.", "A", 300, "", "192.0.2.3"),
		apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: "px", Type: "A", Values: []string{"192.0.2.4"}, Proxied: &proxied},
		upsert("www", "CNAME", 300, "", "a.example.net"),
		upsert("bad", "MX", 300, "", "mail.example.com"),
		upsert("*.w", "A", 300, "", "192.0.2.5"),
	))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]apiv1.Code{}
	for _, pr := range pv.Problems {
		fields[pr.Field] = pr.Code
	}
	wantFields := map[string]apiv1.Code{"changes[1]": apiv1.CodeInvalidArgument, "changes[2].proxied": apiv1.CodeFailedPrecondition,
		"changes[3].type": apiv1.CodeInvalidArgument, "changes[4].values[0]": apiv1.CodeInvalidArgument}
	for f, c := range wantFields {
		if fields[f] != c {
			t.Fatalf("problem %s: got %v in %+v", f, fields[f], pv.Problems)
		}
	}
	if !hasWarning(pv.Items[0].Warnings, apiv1.WarnNoVersion) {
		t.Fatalf("no_version warning %+v", pv.Items[0])
	}
	wild := pv.Items[len(pv.Items)-1]
	if wild.Name != "*.w" || !hasWarning(wild.Warnings, apiv1.WarnWildcard) {
		t.Fatalf("wildcard warning %+v", wild)
	}
	if _, err := f.svc.ApplyChanges(f.ctx, p.ID, "example.com", changeSet(upsert("www", "A", 300, "", "192.0.2.2"), upsert("www", "CNAME", 300, "", "a.example.net"))); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("apply with a problem: %v", err)
	}
	if _, v := f.dns.Record("www.example.com", "A"); !slices.Equal(v, []string{"192.0.2.1"}) {
		t.Fatalf("written despite a problem: %v", v)
	}
	if _, err := f.svc.ListRecords(f.ctx, p.ID, "example.org", acmedns.ListOptions{}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("zone of no provider: %v", err)
	}
	if _, err := f.svc.PreviewChanges(f.ctx, p.ID, "example.com", apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("empty change set: %v", err)
	}
	// Limits.
	if _, err := f.svc.ListRecords(f.ctx, p.ID, "example.com", acmedns.ListOptions{MaxRecords: 2}); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("record limit: %v", err)
	}
	if _, err := f.svc.ListRecords(f.ctx, p.ID, "example.com", acmedns.ListOptions{MaxSets: 2}); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("set limit: %v", err)
	}
	if _, err := f.svc.ListRecords(f.ctx, p.ID, "example.com", acmedns.ListOptions{Timeout: time.Nanosecond}); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("time limit: %v", err)
	}
}

// TestCloudflareRecords: proxied is read and kept, comments and tags stay
// on edited records, TTL 1 is automatic and below 60 is raised, sets the
// editor cannot represent are read-only.
func TestCloudflareRecords(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSCloudflare)
	ctx := f.ctx
	on := true
	f.dns.SetRecord("cdn.example.com", "A", 1, "192.0.2.10")
	f.dns.SetFeature("cdn.example.com", "A", dnstest.Feature{Proxied: &on, Comment: "origin web-1", Tags: []string{"team:web"}})
	f.dns.SetRecord("mixed.example.com", "A", 300, "192.0.2.20", "192.0.2.21")
	f.dns.SetProxied("mixed.example.com", "A", "192.0.2.21", true)
	f.dns.SetRecord("ptr.example.com", "PTR", 300, "host.example.com")
	f.dns.SetRecord("flat.example.com", "CNAME", 300, "x.example.org")
	f.dns.SetFeature("flat.example.com", "CNAME", dnstest.Feature{Settings: map[string]bool{"flatten_cname": true}})
	f.dns.SetRecord("example.net", "CNAME", 300, "target.example.org")

	zr, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cdn := findSet(zr.Sets, "cdn", "A")
	if cdn == nil || cdn.Proxied == nil || !*cdn.Proxied || cdn.TTL != 0 || cdn.ReadOnly {
		t.Fatalf("proxied set %+v", cdn)
	}
	for _, k := range []struct {
		name string
		t    apiv1.RecordType
		why  string
	}{{"mixed", "A", "differ"}, {"ptr", "PTR", "PTR records"}, {"flat", "CNAME", "flatten_cname"}} {
		rs := findSet(zr.Sets, k.name, k.t)
		if rs == nil || !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, k.why) {
			t.Fatalf("%s %s: %+v", k.name, k.t, rs)
		}
	}
	if rs := findSet(zr.Sets, "@", "NS"); rs != nil {
		t.Fatalf("cloudflare lists its own nameservers %+v", rs)
	}
	zn, err := f.svc.ListRecords(ctx, p.ID, "example.net", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zn.Sets, "@", "CNAME"); rs == nil || !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, "flattened") {
		t.Fatalf("apex CNAME %+v", rs)
	}

	// Adding a value keeps proxied (not sent) and the kept record's
	// comment and tags.
	res, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("cdn", "A", 0, cdn.Version, "192.0.2.10", "192.0.2.11"),
		upsert("low", "TXT", 30, "", "x")))
	if err != nil || res.Items[0].Error != nil || res.Items[1].Error != nil {
		t.Fatalf("apply: %v %+v", err, res.Items)
	}
	if after := res.Items[0].After; after.Proxied == nil || !*after.Proxied {
		t.Fatalf("proxied dropped %+v", after)
	}
	if !hasWarning(res.Items[1].Warnings, apiv1.WarnLowTTLAtProvider) || res.Items[1].After.TTL != 60 {
		t.Fatalf("TTL 30 %+v", res.Items[1])
	}
	recs := f.dns.Recs("cdn.example.com", "A")
	if len(recs) != 2 || !recs[0].Proxied || !recs[1].Proxied || recs[0].Comment != "origin web-1" || !slices.Equal(recs[0].Tags, []string{"team:web"}) || recs[1].Comment != "" {
		t.Fatalf("records %+v", recs)
	}
	if ttl, _ := f.dns.Record("low.example.com", "TXT"); ttl != 60 {
		t.Fatalf("low TTL %d", ttl)
	}
	// Turning proxied off is explicit.
	off := false
	cdn2, _ := f.svc.ReadRecordSet(ctx, p.ID, "example.com", "cdn", "A")
	res, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: "cdn", Type: "A", TTL: 300,
		Values: cdn2.Values, Proxied: &off, Version: cdn2.Version}))
	if err != nil || res.Items[0].Error != nil {
		t.Fatalf("proxied off: %v %+v", err, res.Items)
	}
	if recs := f.dns.Recs("cdn.example.com", "A"); recs[0].Proxied || recs[0].TTL != 300 || recs[0].Comment != "origin web-1" {
		t.Fatalf("after proxied off %+v", recs)
	}
	// A read-only set cannot be changed.
	mixed := findSet(zr.Sets, "mixed", "A")
	_, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("mixed", "A", 300, mixed.Version, "192.0.2.20")))
	if e, ok := err.(*apiv1.Error); !ok || e.Code != apiv1.CodeFailedPrecondition || e.Field != "changes[0].name" {
		t.Fatalf("read-only change: %v", err)
	}

	// Import into a hosted domain: the proxied record publishes its
	// origin; the flattened apex CNAME becomes ALIAS; PTR is skipped.
	imp, err := f.svc.ImportFromProvider(ctx, p.ID, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(imp.Skipped, func(w apiv1.DNSWarning) bool { return w.Name == "ptr" && w.Code == apiv1.WarnUnsupportedType }) {
		t.Fatalf("PTR not skipped: %+v", imp.Skipped)
	}
	if rs := findSet(imp.Sets, "mixed", "A"); rs == nil || rs.Proxied != nil || !hasWarning(imp.Warnings, apiv1.WarnProxiedExposesAddress) {
		t.Fatalf("mixed proxied import %+v %+v", rs, imp.Warnings)
	}
	imn, err := f.svc.ImportFromProvider(ctx, p.ID, "example.net")
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(imn.Sets, "@", "ALIAS"); rs == nil || rs.Values[0] != "target.example.org" || !hasWarning(imn.Warnings, apiv1.WarnApexCNAMEAsAlias) {
		t.Fatalf("apex CNAME import %+v %+v", imn.Sets, imn.Warnings)
	}
}

// TestRoute53Records: alias and weighted record sets are read-only; the
// import makes an apex alias an ALIAS and skips what has no equivalent.
func TestRoute53Records(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSRoute53)
	ctx := f.ctx
	f.dns.SetRecord("example.com", "A", 300, "192.0.2.1")
	f.dns.SetFeature("example.com", "A", dnstest.Feature{AliasTarget: "d111.cloudfront.net", AliasZone: "Z2FDTNDATAQYW2"})
	f.dns.SetRecord("w.example.com", "A", 60, "192.0.2.5")
	f.dns.SetFeature("w.example.com", "A", dnstest.Feature{Weighted: true})
	f.dns.SetRecord("api.example.com", "CNAME", 60, "lb.example.net")
	f.dns.SetFeature("api.example.com", "CNAME", dnstest.Feature{AliasTarget: "lb-1.elb.amazonaws.com", AliasZone: "Z35SXDOTRQ7X7K"})
	f.dns.SetRecord("ok.example.com", "TXT", 60, "fine")
	f.dns.SetPageSize(2)

	zr, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zr.Sets, "@", "A"); rs == nil || !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, "alias to d111.cloudfront.net") {
		t.Fatalf("alias %+v", rs)
	}
	n := 0
	for _, rs := range zr.Sets {
		if rs.Name == "w" {
			n++
			if !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, "weighted") {
				t.Fatalf("weighted %+v", rs)
			}
		}
	}
	if n != 1 {
		t.Fatalf("weighted sets shown %d times", n)
	}
	pv, _ := f.svc.PreviewChanges(ctx, p.ID, "example.com", changeSet(upsert("w", "A", 60, "", "192.0.2.6")))
	if len(pv.Problems) != 1 || pv.Problems[0].Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("weighted change %+v", pv.Problems)
	}
	imp, err := f.svc.ImportFromProvider(ctx, p.ID, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(imp.Sets, "@", "ALIAS"); rs == nil || rs.Values[0] != "d111.cloudfront.net" {
		t.Fatalf("apex alias import %+v", imp.Sets)
	}
	skipped := map[string]string{}
	for _, w := range imp.Skipped {
		skipped[w.Name+"/"+string(w.Type)] = w.Code
	}
	for k, code := range map[string]string{"w/A": apiv1.WarnUnsupportedType, "api/CNAME": apiv1.WarnUnsupportedType, "@/NS": apiv1.WarnApexNSReplaced,
		"@/SOA": apiv1.WarnSOAIgnored} {
		if skipped[k] != code {
			t.Fatalf("skipped %s: %q in %+v", k, skipped[k], imp.Skipped)
		}
	}
	if findSet(imp.Sets, "ok", "TXT") == nil {
		t.Fatalf("plain set not imported %+v", imp.Sets)
	}
}

// TestAzureRecords: alias record sets are read-only; metadata stays when
// a set is edited.
func TestAzureRecords(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSAzure)
	ctx := f.ctx
	f.dns.SetRecord("al.example.com", "A", 300, "192.0.2.1")
	f.dns.SetFeature("al.example.com", "A", dnstest.Feature{AzureTarget: "/subscriptions/x/resourceGroups/y/providers/Microsoft.Network/publicIPAddresses/ip1"})
	f.dns.SetRecord("md.example.com", "A", 300, "192.0.2.2")
	f.dns.SetFeature("md.example.com", "A", dnstest.Feature{AzureMetadata: map[string]string{"owner": "ops"}})
	zr, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zr.Sets, "al", "A"); rs == nil || !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, "alias") {
		t.Fatalf("alias %+v", rs)
	}
	md := findSet(zr.Sets, "md", "A")
	res, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("md", "A", 120, md.Version, "192.0.2.3")))
	if err != nil || res.Items[0].Error != nil {
		t.Fatalf("apply %v %+v", err, res.Items)
	}
	if m := f.dns.AzureMetadata("md.example.com", "A"); m["owner"] != "ops" {
		t.Fatalf("metadata %v", m)
	}
	imp, err := f.svc.ImportFromProvider(ctx, p.ID, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(imp.Skipped, func(w apiv1.DNSWarning) bool { return w.Name == "al" && w.Code == apiv1.WarnUnsupportedType }) {
		t.Fatalf("azure alias import %+v", imp.Skipped)
	}
}

// TestGoogleRecords: routing policies are read-only.
func TestGoogleRecords(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSGoogle)
	f.dns.SetRecord("geo.example.com", "A", 300, "192.0.2.1")
	f.dns.SetFeature("geo.example.com", "A", dnstest.Feature{GoogleRouting: `{"geo":{"items":[{"location":"us-east1","rrdatas":["192.0.2.1"]}]}}`})
	zr, err := f.svc.ListRecords(f.ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zr.Sets, "geo", "A"); rs == nil || !rs.ReadOnly || !strings.Contains(rs.ReadOnlyReason, "geolocation") {
		t.Fatalf("routing policy %+v", rs)
	}
	pv, _ := f.svc.PreviewChanges(f.ctx, p.ID, "example.com", changeSet(apiv1.DNSChange{Op: apiv1.DNSDelete, Name: "geo", Type: "A"}))
	if len(pv.Problems) != 1 || pv.Problems[0].Field != "changes[0].name" {
		t.Fatalf("routing policy delete %+v", pv.Problems)
	}
}

// TestRFC2136Records: other types are read-only; a refused zone transfer
// is reported, and sets are still read and changed by name.
func TestRFC2136Records(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSRFC2136)
	ctx := f.ctx
	f.dns.SetRecord("ptr.example.com", "PTR", 300, "host.example.com")
	f.dns.SetRecord("www.example.com", "A", 300, "192.0.2.1")
	zr, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zr.Sets, "ptr", "PTR"); rs == nil || !rs.ReadOnly {
		t.Fatalf("PTR %+v", rs)
	}
	f.dns.RefuseTransfers(true)
	_, err = f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "allow transfers") || !strings.Contains(err.Error(), "REFUSED") {
		t.Fatalf("refused transfer: %v", err)
	}
	cur, err := f.svc.ReadRecordSet(ctx, p.ID, "example.com", "www", "A")
	if err != nil || cur == nil || cur.Version != findSet(zr.Sets, "www", "A").Version {
		t.Fatalf("read by name: %v %+v", err, cur)
	}
	cs := changeSet(upsert("www", "A", 300, cur.Version, "192.0.2.2"), upsert("byname", "TXT", 300, "", "hello"))
	pv, err := f.svc.PreviewChanges(ctx, p.ID, "example.com", cs)
	if err != nil || len(pv.Problems) > 0 || !hasWarning(pv.Warnings, apiv1.WarnTransferRefused) {
		t.Fatalf("preview by name: %v %+v", err, pv)
	}
	res, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", cs)
	if err != nil || res.Items[0].Error != nil || res.Items[1].Error != nil {
		t.Fatalf("apply by name: %v %+v", err, res.Items)
	}
	if _, v := f.dns.Record("www.example.com", "A"); !slices.Equal(v, []string{"192.0.2.2"}) {
		t.Fatalf("www %v", v)
	}
	if _, err := f.svc.ImportFromProvider(ctx, p.ID, "example.com"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("import without transfer: %v", err)
	}
}

// TestRecordOwners: managed zone records and DNS-01 challenges in flight
// are marked with their owner and locked.
func TestRecordOwners(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSCloudflare)
	ctx := f.ctx
	f.dns.SetRecord("edge.example.com", "A", 300, "192.0.2.50")
	err := f.st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_managed_records (zone_id, name, type, provider_id, managed, created_at) VALUES (?, ?, ?, ?, 1, ?)`,
			"zone_test", "edge.example.com", "A", p.ID, 1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Present(ctx, p.ID, "example.com", []string{"token-value"}); err != nil {
		t.Fatal(err)
	}
	zr, err := f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rs := findSet(zr.Sets, "edge", "A"); rs == nil || rs.Owner != apiv1.OwnerZone || rs.OwnerRef != "zone_test" {
		t.Fatalf("zone record %+v", rs)
	}
	if rs := findSet(zr.Sets, "_acme-challenge", "TXT"); rs == nil || rs.Owner != apiv1.OwnerACME {
		t.Fatalf("challenge %+v", rs)
	}
	_, err = f.svc.ApplyChanges(ctx, p.ID, "example.com", changeSet(upsert("edge", "A", 300, "", "192.0.2.51")))
	if e, ok := err.(*apiv1.Error); !ok || e.Code != apiv1.CodeFailedPrecondition || e.Field != "changes[0].name" ||
		e.Details["owner"] != "zone" || e.Details["owner_ref"] != "zone_test" {
		t.Fatalf("owned change: %v", err)
	}
	pv, _ := f.svc.PreviewChanges(ctx, p.ID, "example.com", changeSet(upsert("edge", "TXT", 300, "", "note")))
	if len(pv.Problems) > 0 || !hasWarning(pv.Items[0].Warnings, apiv1.WarnOwnedRecord) {
		t.Fatalf("next to an owned set %+v", pv)
	}
	imp, err := f.svc.ImportFromProvider(ctx, p.ID, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if findSet(imp.Sets, "_acme-challenge", "TXT") != nil || findSet(imp.Sets, "edge", "A") == nil || !hasWarning(imp.Warnings, apiv1.WarnOwnedRecord) {
		t.Fatalf("import of owned sets %+v %+v", imp.Sets, imp.Warnings)
	}
	// Owned keys absent at the provider cannot be created either: a managed
	// address record not (yet) written, and a running challenge whose TXT
	// is gone at the provider.
	err = f.st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_managed_records (zone_id, name, type, provider_id, managed, created_at) VALUES (?, ?, ?, ?, 1, ?)`,
			"zone_gone", "gone.example.com", "A", p.ID, 1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	create := changeSet(upsert("gone", "A", 300, "", "192.0.2.9"))
	pv, err = f.svc.PreviewChanges(ctx, p.ID, "example.com", create)
	if err != nil || len(pv.Problems) != 1 || pv.Problems[0].Field != "changes[0].name" || pv.Problems[0].Code != apiv1.CodeFailedPrecondition ||
		pv.Problems[0].Details["owner"] != "zone" || pv.Problems[0].Details["owner_ref"] != "zone_gone" || !strings.Contains(pv.Problems[0].Message, "created") {
		t.Fatalf("create of an owned zone key: %v %+v", err, pv.Problems)
	}
	if _, err := f.svc.ApplyChanges(ctx, p.ID, "example.com", create); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("apply create of an owned zone key: %v", err)
	}
	if _, v := f.dns.Record("gone.example.com", "A"); len(v) != 0 {
		t.Fatalf("owned key created at the provider: %v", v)
	}
	pv, err = f.svc.PreviewChanges(ctx, p.ID, "example.com", changeSet(apiv1.DNSChange{Op: apiv1.DNSDelete, Name: "gone", Type: apiv1.RecordA}))
	if err != nil || len(pv.Problems) != 0 || pv.Items[0].Action != apiv1.DNSUnchanged {
		t.Fatalf("delete of an absent owned key is a no-op: %v %+v", err, pv)
	}
	if err := f.svc.Present(ctx, p.ID, "other.example.com", []string{"other-token"}); err != nil {
		t.Fatal(err)
	}
	f.dns.SetRecord("_acme-challenge.other.example.com", "TXT", 60) // removed behind Eridian's back
	pv, err = f.svc.PreviewChanges(ctx, p.ID, "example.com", changeSet(upsert("_acme-challenge.other", "TXT", 60, "", "forged")))
	if err != nil || len(pv.Problems) != 1 || pv.Problems[0].Details["owner"] != "acme" || pv.Problems[0].Field != "changes[0].name" {
		t.Fatalf("create of a running challenge: %v %+v", err, pv.Problems)
	}
	_ = f.svc.CleanUp(ctx, p.ID, "other.example.com", []string{"other-token"})
	if err := f.svc.CleanUp(ctx, p.ID, "example.com", []string{"token-value"}); err != nil {
		t.Fatal(err)
	}
	f.dns.SetRecord("_acme-challenge.example.com", "TXT", 60, "left by hand")
	zr, _ = f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	if rs := findSet(zr.Sets, "_acme-challenge", "TXT"); rs == nil || !rs.Owner.Editable() {
		t.Fatalf("after cleanup %+v", rs)
	}
}
