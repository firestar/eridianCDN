package v1

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	v46 "eridian/api/v1/testdata/v46"
	v47 "eridian/api/v1/testdata/v47"
)

func ptrBool(b bool) *bool { return &b }

func sampleDNSDomain() *DNSDomain {
	up := t0.Add(time.Hour)
	return &DNSDomain{Schema: SchemaDNSDomain, ID: fixedID(PrefixDNSDomain, 40), Name: "xn--bcher-kva.example", DisplayName: "bücher.example",
		Backend: DNSBackendEridian, NameserverNodeIDs: []string{fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)},
		DefaultTTL: 3600, SOA: DNSSOA{Contact: "hostmaster@xn--bcher-kva.example"}, Serial: 2026122401,
		SHA256: strings.Repeat("ab", 32), RecordSets: 4, Delegation: DelegationOK,
		CreatedAt: t0, CreatedBy: fixedID(PrefixUser, 5), UpdatedAt: &up, Revision: 3}
}

func sampleDNSDomainRequest() *DNSDomainRequest {
	return &DNSDomainRequest{Schema: SchemaDNSDomainRequest, Name: "example.com", Backend: DNSBackendEridian,
		NameserverNodeIDs: []string{fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)}, DefaultTTL: 300,
		SOA: DNSSOA{Contact: "dns@example.com", NegativeTTL: 60}}
}

func sampleRecordList() *DNSRecordList {
	return &DNSRecordList{Schema: SchemaDNSRecordList, DomainID: fixedID(PrefixDNSDomain, 41), Domain: "example.com",
		Backend: DNSBackendProvider, Revision: 2, ReadAt: &t0, Items: []DNSRecordSet{
			{Name: "@", Type: RecordMX, TTL: 3600, Values: []string{"10 mail.example.com"}, Version: "cf:1a2b"},
			{Name: "_acme-challenge.www", Type: RecordTXT, TTL: 60, Values: []string{"token"}, Owner: OwnerACME, OwnerRef: fixedID(PrefixCertificate, 9), Version: "cf:9f9f"},
			{Name: "cdn", Type: RecordA, Values: []string{"192.0.2.10", "192.0.2.11"}, Owner: OwnerZone, OwnerRef: fixedID(PrefixZone, 8), Proxied: ptrBool(false), Version: "cf:3c4d"},
			{Name: "www", Type: RecordCNAME, Values: []string{"example.com"}, Proxied: ptrBool(true), Version: "cf:5e6f"},
			{Name: "old", Type: "HINFO", Values: []string{"PC Linux"}, ReadOnly: true, ReadOnlyReason: "HINFO records cannot be edited here"},
		},
		Warnings: []DNSWarning{{Code: WarnUnsupportedType, Name: "old", Type: "HINFO", Message: "HINFO is shown read-only"}}}
}

func sampleChangeSet() *DNSChangeSet {
	return &DNSChangeSet{Schema: SchemaDNSChangeSet, ExpectedRevision: 3, Comment: "move www", Changes: []DNSChange{
		{Op: DNSUpsert, Name: "www", Type: RecordA, TTL: 300, Values: []string{"192.0.2.20"}, Version: "5e6f0011aabbccdd"},
		{Op: DNSDelete, Name: "old", Type: RecordTXT},
		{Op: DNSUpsert, Name: "@", Type: RecordCAA, Values: []string{`0 issue "letsencrypt.org"`}},
	}}
}

func sampleChangePreview() *DNSChangePreview {
	after := DNSRecordSet{Name: "www", Type: RecordA, TTL: 300, Values: []string{"192.0.2.20"}}
	before := DNSRecordSet{Name: "www", Type: RecordA, TTL: 300, Values: []string{"192.0.2.10"}, Version: "5e6f0011aabbccdd"}
	return &DNSChangePreview{Schema: SchemaDNSChangePreview, DomainID: fixedID(PrefixDNSDomain, 40), Domain: "example.com",
		Revision: 3, Serial: 2026122401, Items: []DNSChangeItem{
			{Name: "www", Type: RecordA, Action: DNSUpdate, Before: &before, After: &after},
			{Name: "@", Type: RecordMX, Action: DNSRemove, Before: &DNSRecordSet{Name: "@", Type: RecordMX, Values: []string{"10 mail.example.com"}},
				Warnings: []DNSWarning{{Code: WarnMailRecords, Name: "@", Type: RecordMX, Message: "mail for example.com stops being delivered"}}},
		},
		Problems: []DNSProblem{{Field: "changes[2].values[0]", Code: CodeInvalidArgument, Message: "CAA tag \"foo\" must be one of issue, ..."}},
		Skipped:  []DNSWarning{{Code: WarnSOAIgnored, Name: "@", Type: "SOA", Message: "the SOA follows the domain's settings"}},
		ChangeSet: &DNSChangeSet{Schema: SchemaDNSChangeSet, ExpectedRevision: 3, UndoOf: 7, Changes: []DNSChange{
			{Op: DNSUpsert, Name: "www", Type: RecordA, TTL: 300, Values: []string{"192.0.2.10"}}}}}
}

func sampleHistoryEntry() *DNSHistoryEntry {
	after := DNSRecordSet{Name: "www", Type: RecordA, TTL: 300, Values: []string{"192.0.2.20"}}
	return &DNSHistoryEntry{Schema: SchemaDNSHistoryEntry, DomainID: fixedID(PrefixDNSDomain, 40), Seq: 8, At: t0,
		Actor: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 5)}, ActorName: "Ops Owner", Kind: HistoryUndo, Comment: "undo 7",
		Revision: 4, Serial: 2026122402, UndoOf: 7, Items: []DNSChangeItem{{Name: "www", Type: RecordA, Action: DNSCreate, After: &after}}}
}

func sampleDelegation() *DNSDelegation {
	return &DNSDelegation{Schema: SchemaDNSDelegation, DomainID: fixedID(PrefixDNSDomain, 40), Domain: "example.com",
		Nameservers: []DNSNameserverTarget{
			{NodeID: fixedID(PrefixNode, 1), NodeName: "sfo-edge-01", Name: "ns1.example.com", Addresses: []string{"192.0.2.53", "2001:db8::53"}, Glue: true},
			{NodeID: fixedID(PrefixNode, 2), NodeName: "fra-edge-01", Name: "ns2.example.net", Addresses: []string{"198.51.100.53"},
				Problems: []string{"port 53 is not reachable from the internet (last port check)"}},
		},
		Instructions: []string{"At your registrar, open the nameserver settings of example.com.",
			"Register the host ns1.example.com with the addresses 192.0.2.53 and 2001:db8::53 (glue).",
			"Replace the nameservers with ns1.example.com and ns2.example.net."},
		Check: &DNSDelegationCheck{CheckedAt: t0, State: DelegationMismatch, Message: "the parent lists one of two nameservers",
			ParentNS: []string{"ns1.example.com", "ns1.oldhost.example"}, Missing: []string{"ns2.example.net"}, Extra: []string{"ns1.oldhost.example"},
			GlueOK: true, DSAtParent: true, Servers: []DNSServerCheck{
				{Name: "ns1.example.com", Address: "192.0.2.53", Authoritative: true, Serial: 2026122401},
				{Name: "ns2.example.net", Address: "198.51.100.53", Error: "timeout"}}}}
}

func sampleNameserverReport() *NameserverReport {
	return &NameserverReport{Features: []string{FeatureNameserver, FeatureDNSAlias}, Listening: true, Listen: ":53",
		Domains: []NameserverDomainReport{
			{ID: fixedID(PrefixDNSDomain, 40), Serial: 2026122401, SHA256: strings.Repeat("ab", 32), State: NSServing, LoadedAt: &t0},
			{ID: fixedID(PrefixDNSDomain, 42), State: NSError, Error: "digest mismatch"}},
		Counters:  NameserverCounters{Queries: 120, NoError: 100, NXDomain: 15, Refused: 5, Truncated: 2, TCP: 3},
		LastError: "digest mismatch", LastErrorAt: &t0}
}

func sampleNameserverList() *DNSNameserverList {
	return &DNSNameserverList{Schema: SchemaDNSNameserverList, Items: []DNSNameserver{
		{NodeID: fixedID(PrefixNode, 1), NodeName: "sfo-edge-01", Version: "1.3.0", Supported: true, Enabled: true,
			PublicName: "ns1.example.com", Listen: ":53", Addresses: []string{"192.0.2.53"}, DomainIDs: []string{fixedID(PrefixDNSDomain, 40)},
			Report: sampleNameserverReport(), ReportedAt: &t0},
		{NodeID: fixedID(PrefixNode, 3), NodeName: "old-edge", Version: "1.2.1", Problems: []string{"runs 1.2.1, which has no nameserver: upgrade it first"}},
	}}
}

func sampleDomainStatus() *DNSDomainStatus {
	return &DNSDomainStatus{Schema: SchemaDNSDomainStatus, DomainID: fixedID(PrefixDNSDomain, 40), Serial: 2026122401, SHA256: strings.Repeat("ab", 32),
		Servers: []DNSDomainServer{
			{NodeID: fixedID(PrefixNode, 1), NodeName: "sfo-edge-01", Name: "ns1.example.com", State: NSServing, Serial: 2026122401, ReportedAt: &t0},
			{NodeID: fixedID(PrefixNode, 2), NodeName: "fra-edge-01", Name: "ns2.example.net", State: NSStale, Serial: 2026122400, Error: "controller unreachable"}}}
}

func sampleNameserverZone() *NameserverZone {
	return &NameserverZone{Schema: SchemaNameserverZone, DomainID: fixedID(PrefixDNSDomain, 40), Name: "example.com", Serial: 2026122401,
		SOA:         DNSSOA{}.EffectiveSOA("example.com", "ns1.example.com"),
		Nameservers: []string{"ns1.example.com", "ns2.example.net"},
		RecordSets: []NameserverRecordSet{
			{Name: "@", Type: RecordALIAS, TTL: 300, Values: []string{"lb.example.net"}},
			{Name: "@", Type: RecordMX, TTL: 3600, Values: []string{"10 mail.example.com", "20 mail2.example.com"}},
			{Name: "_dmarc", Type: RecordTXT, TTL: 3600, Values: []string{"v=DMARC1; p=reject"}},
			{Name: "ns1", Type: RecordA, TTL: 3600, Values: []string{"192.0.2.53"}},
			{Name: "sub", Type: RecordNS, TTL: 3600, Values: []string{"ns.sub.example.com"}},
			{Name: "ns.sub", Type: RecordA, TTL: 3600, Values: []string{"192.0.2.54"}},
			{Name: "*.cdn", Type: RecordCNAME, TTL: 300, Values: []string{"edge.example.net"}},
		}, GeneratedAt: t0}
}

func nameserverSnapshot() *ClusterSnapshot {
	s := sampleSnapshot()
	s.Nameserver = &NodeNameserver{Listen: ":53", PublicName: "ns1.example.com", Domains: []NodeDNSDomain{
		{ID: fixedID(PrefixDNSDomain, 40), Name: "example.com", Serial: 2026122401, SHA256: strings.Repeat("ab", 32), Size: 1200}}}
	return s
}

func nameserverHeartbeat() *Heartbeat {
	hb := sampleHeartbeat()
	hb.Nameserver = sampleNameserverReport()
	return hb
}

func TestDNSGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"dns_domain.json", SchemaDNSDomain, sampleDNSDomain(), func() any { return &DNSDomain{} }},
		{"dns_domain_request.json", SchemaDNSDomainRequest, sampleDNSDomainRequest(), func() any { return &DNSDomainRequest{} }},
		{"dns_record_list.json", SchemaDNSRecordList, sampleRecordList(), func() any { return &DNSRecordList{} }},
		{"dns_change_set.json", SchemaDNSChangeSet, sampleChangeSet(), func() any { return &DNSChangeSet{} }},
		{"dns_change_preview.json", SchemaDNSChangePreview, sampleChangePreview(), func() any { return &DNSChangePreview{} }},
		{"dns_change_result.json", SchemaDNSChangeResult, &DNSChangeResult{Schema: SchemaDNSChangeResult, DomainID: fixedID(PrefixDNSDomain, 40),
			Revision: 4, Serial: 2026122402, HistorySeq: 8, Items: sampleChangePreview().Items[:1]}, func() any { return &DNSChangeResult{} }},
		{"dns_history_entry.json", SchemaDNSHistoryEntry, sampleHistoryEntry(), func() any { return &DNSHistoryEntry{} }},
		{"dns_import_request.json", SchemaDNSImportRequest, &DNSImportRequest{Schema: SchemaDNSImportRequest, Source: ImportProvider,
			ProviderID: fixedID(PrefixDNSProvider, 11), Mode: ImportReplace}, func() any { return &DNSImportRequest{} }},
		{"dns_delegation.json", SchemaDNSDelegation, sampleDelegation(), func() any { return &DNSDelegation{} }},
		{"dns_domain_status.json", SchemaDNSDomainStatus, sampleDomainStatus(), func() any { return &DNSDomainStatus{} }},
		{"dns_nameserver_list.json", SchemaDNSNameserverList, sampleNameserverList(), func() any { return &DNSNameserverList{} }},
		{"nameserver_zone.json", SchemaNameserverZone, sampleNameserverZone(), func() any { return &NameserverZone{} }},
		{"heartbeat_nameserver.json", SchemaHeartbeat, nameserverHeartbeat(), func() any { return &Heartbeat{} }},
		{"cluster_snapshot_nameserver.json", SchemaClusterSnapshot, nameserverSnapshot(), func() any { return &ClusterSnapshot{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

// wantField checks err is an invalid_argument (or code) with field.
func wantField(t *testing.T, name string, err error, field string) {
	t.Helper()
	var e *Error
	if field == "" {
		if err != nil {
			t.Errorf("%s: unexpected %v", name, err)
		}
		return
	}
	if !errors.As(err, &e) || e.Field != field {
		t.Errorf("%s: want field %q, got %v", name, field, err)
	}
}

func TestDNSDomainRequestValidate(t *testing.T) {
	r := sampleDNSDomainRequest()
	r.Name = " Bücher.Example. "
	if err := r.Validate(); err != nil || r.Name != "xn--bcher-kva.example" {
		t.Fatalf("normalize: %v %q", err, r.Name)
	}
	for name, c := range map[string]struct {
		mut   func(*DNSDomainRequest)
		field string
	}{
		"ok":             {func(*DNSDomainRequest) {}, ""},
		"no nameservers": {func(r *DNSDomainRequest) { r.NameserverNodeIDs = nil }, ""},
		"provider": {func(r *DNSDomainRequest) {
			*r = DNSDomainRequest{Schema: SchemaDNSDomainRequest, Name: "example.com", Backend: DNSBackendProvider, ProviderID: fixedID(PrefixDNSProvider, 1)}
		}, ""},
		"bad name":               {func(r *DNSDomainRequest) { r.Name = "exa_mple.com" }, "name"},
		"single label":           {func(r *DNSDomainRequest) { r.Name = "com" }, "name"},
		"wildcard":               {func(r *DNSDomainRequest) { r.Name = "*.example.com" }, "name"},
		"backend":                {func(r *DNSDomainRequest) { r.Backend = "bind" }, "backend"},
		"provider id on eridian": {func(r *DNSDomainRequest) { r.ProviderID = fixedID(PrefixDNSProvider, 1) }, "provider_id"},
		"provider without id": {func(r *DNSDomainRequest) {
			r.Backend, r.NameserverNodeIDs, r.SOA = DNSBackendProvider, nil, DNSSOA{}
		}, "provider_id"},
		"provider with servers": {func(r *DNSDomainRequest) { r.Backend, r.ProviderID = DNSBackendProvider, fixedID(PrefixDNSProvider, 1) }, "nameserver_node_ids"},
		"provider with soa": {func(r *DNSDomainRequest) {
			r.Backend, r.ProviderID, r.NameserverNodeIDs = DNSBackendProvider, fixedID(PrefixDNSProvider, 1), nil
		}, "soa"},
		"dup server": {func(r *DNSDomainRequest) {
			r.NameserverNodeIDs = []string{fixedID(PrefixNode, 1), fixedID(PrefixNode, 1)}
		}, "nameserver_node_ids[1]"},
		"too many servers": {func(r *DNSDomainRequest) {
			r.NameserverNodeIDs = nil
			for i := 0; i < MaxDomainNameservers+1; i++ {
				r.NameserverNodeIDs = append(r.NameserverNodeIDs, fixedID(PrefixNode, byte(i+1)))
			}
		}, "nameserver_node_ids"},
		"ttl":           {func(r *DNSDomainRequest) { r.DefaultTTL = 10 }, "default_ttl"},
		"soa contact":   {func(r *DNSDomainRequest) { r.SOA.Contact = "not an email" }, "soa.contact"},
		"soa name form": {func(r *DNSDomainRequest) { r.SOA.Contact = "Ops <ops@example.com>" }, "soa.contact"},
		"soa refresh":   {func(r *DNSDomainRequest) { r.SOA.Refresh = 5 }, "soa.refresh"},
		"soa expire":    {func(r *DNSDomainRequest) { r.SOA.Expire, r.SOA.Refresh, r.SOA.Retry = 4000, 3600, 600 }, "soa.expire"},
		"soa primary":   {func(r *DNSDomainRequest) { r.SOA.PrimaryNS = "_x.example.com" }, "soa.primary_ns"},
	} {
		r := sampleDNSDomainRequest()
		c.mut(r)
		wantField(t, name, r.Validate(), c.field)
	}
	s := DNSSOA{Contact: "first.last@example.com"}
	if s.RName() != `first\.last.example.com` {
		t.Errorf("rname %q", s.RName())
	}
}

func TestNormalizeRecordSet(t *testing.T) {
	rs := DNSRecordSet{Name: "WWW.example.com.", Type: RecordA, Values: []string{"192.0.2.2", " 192.0.2.1", "192.0.2.2"}}
	if err := NormalizeRecordSet(&rs, "example.com", true); err != nil || rs.Name != "www" || !slices.Equal(rs.Values, []string{"192.0.2.1", "192.0.2.2"}) {
		t.Fatalf("normalize: %v %+v", err, rs)
	}
	for name, c := range map[string]struct {
		rs     DNSRecordSet
		hosted bool
		field  string
	}{
		"ok":               {DNSRecordSet{Name: "@", Type: RecordMX, Values: []string{"10 mail.example.com"}}, true, ""},
		"bad type":         {DNSRecordSet{Name: "a", Type: "SOA", Values: []string{"x"}}, true, "type"},
		"no values":        {DNSRecordSet{Name: "a", Type: RecordA}, true, "values"},
		"bad value":        {DNSRecordSet{Name: "a", Type: RecordA, Values: []string{"192.0.2.1", "x"}}, true, "values[1]"},
		"ttl":              {DNSRecordSet{Name: "a", Type: RecordA, TTL: 1, Values: []string{"192.0.2.1"}}, true, "ttl"},
		"two cname":        {DNSRecordSet{Name: "a", Type: RecordCNAME, Values: []string{"b.example.com", "c.example.com"}}, true, "values"},
		"cname self":       {DNSRecordSet{Name: "a", Type: RecordCNAME, Values: []string{"a.example.com"}}, true, "values"},
		"alias provider":   {DNSRecordSet{Name: "@", Type: RecordALIAS, Values: []string{"lb.example.net"}}, false, "type"},
		"alias not apex":   {DNSRecordSet{Name: "www", Type: RecordALIAS, Values: []string{"lb.example.net"}}, true, "name"},
		"srv name":         {DNSRecordSet{Name: "sip", Type: RecordSRV, Values: []string{"1 1 5060 sip.example.com"}}, true, "name"},
		"srv ok":           {DNSRecordSet{Name: "_sip._tcp", Type: RecordSRV, Values: []string{"1 1 5060 sip.example.com"}}, true, ""},
		"proxied hosted":   {DNSRecordSet{Name: "a", Type: RecordA, Values: []string{"192.0.2.1"}, Proxied: ptrBool(true)}, true, "proxied"},
		"proxied mx":       {DNSRecordSet{Name: "@", Type: RecordMX, Values: []string{"10 mx.example.com"}, Proxied: ptrBool(false)}, false, "proxied"},
		"proxied ok":       {DNSRecordSet{Name: "a", Type: RecordA, Values: []string{"192.0.2.1"}, Proxied: ptrBool(true)}, false, ""},
		"wildcard ns":      {DNSRecordSet{Name: "*.x", Type: RecordNS, Values: []string{"ns.example.net"}}, true, "name"},
		"outside":          {DNSRecordSet{Name: "a.example.org.", Type: RecordA, Values: []string{"192.0.2.1"}}, true, "name"},
		"owner":            {DNSRecordSet{Name: "a", Type: RecordA, Values: []string{"192.0.2.1"}, Owner: "robot"}, true, "owner"},
		"underscore owner": {DNSRecordSet{Name: "_dmarc", Type: RecordTXT, Values: []string{"v=DMARC1; p=none"}}, true, ""},
	} {
		rs := c.rs
		wantField(t, name, NormalizeRecordSet(&rs, "example.com", c.hosted), c.field)
	}
	if HostedVersion(DNSRecordSet{TTL: 1, Values: []string{"a"}}) == HostedVersion(DNSRecordSet{TTL: 2, Values: []string{"a"}}) {
		t.Error("version ignores the TTL")
	}
}

func TestCheckRecordSets(t *testing.T) {
	set := func(name string, typ RecordType, v string) DNSRecordSet {
		return DNSRecordSet{Name: name, Type: typ, Values: []string{v}}
	}
	ok := []DNSRecordSet{set("@", RecordALIAS, "lb.example.net"), set("@", RecordMX, "10 mx.example.com"), set("@", RecordTXT, "v=spf1 -all"),
		set("www", RecordCNAME, "lb.example.net"), set("sub", RecordNS, "ns.sub.example.com"), set("ns.sub", RecordA, "192.0.2.1"),
		set("ns.sub", RecordAAAA, "2001:db8::1"), set("*", RecordA, "192.0.2.9")}
	if err := CheckRecordSets(ok, true); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		sets   []DNSRecordSet
		hosted bool
		field  string
	}{
		"duplicate":        {[]DNSRecordSet{set("a", RecordA, "192.0.2.1"), set("a", RecordA, "192.0.2.2")}, true, "record_sets[1]"},
		"cname and a":      {[]DNSRecordSet{set("a", RecordCNAME, "b.example.com"), set("a", RecordA, "192.0.2.2")}, true, "record_sets[1].type"},
		"cname and txt":    {[]DNSRecordSet{set("a", RecordTXT, "x"), set("a", RecordCNAME, "b.example.com")}, false, "record_sets[1].type"},
		"apex cname":       {[]DNSRecordSet{set("@", RecordCNAME, "b.example.com")}, false, "record_sets[0].type"},
		"alias and a":      {[]DNSRecordSet{set("@", RecordALIAS, "b.example.com"), set("@", RecordA, "192.0.2.2")}, true, "record_sets[1].type"},
		"hosted apex ns":   {[]DNSRecordSet{set("@", RecordNS, "ns.example.net")}, true, "record_sets[0].type"},
		"provider apex ns": {[]DNSRecordSet{set("@", RecordNS, "ns.example.net")}, false, ""},
		"ns and txt":       {[]DNSRecordSet{set("sub", RecordNS, "ns.example.net"), set("sub", RecordTXT, "x")}, true, "record_sets[1].type"},
		"below delegation": {[]DNSRecordSet{set("sub", RecordNS, "ns.example.net"), set("x.y.sub", RecordTXT, "x")}, true, "record_sets[1].type"},
		"glue below":       {[]DNSRecordSet{set("sub", RecordNS, "ns.example.net"), set("x.y.sub", RecordA, "192.0.2.1")}, true, ""},
	} {
		wantField(t, name, CheckRecordSets(c.sets, c.hosted), c.field)
	}
}

func TestDNSChangeSetValidate(t *testing.T) {
	for name, c := range map[string]struct {
		mut   func(*DNSChangeSet)
		field string
	}{
		"ok":            {func(*DNSChangeSet) {}, ""},
		"empty":         {func(c *DNSChangeSet) { c.Changes = nil }, "changes"},
		"op":            {func(c *DNSChangeSet) { c.Changes[0].Op = "replace" }, "changes[0].op"},
		"upsert values": {func(c *DNSChangeSet) { c.Changes[0].Values = nil }, "changes[0].values"},
		"delete values": {func(c *DNSChangeSet) { c.Changes[1].Values = []string{"x"} }, "changes[1].values"},
		"type":          {func(c *DNSChangeSet) { c.Changes[2].Type = "PTR" }, "changes[2].type"},
		"comment":       {func(c *DNSChangeSet) { c.Comment = "line\nbreak" }, "comment"},
		"too many": {func(c *DNSChangeSet) {
			for len(c.Changes) <= MaxDNSChanges {
				c.Changes = append(c.Changes, c.Changes[1])
			}
		}, "changes"},
	} {
		cs := sampleChangeSet()
		c.mut(cs)
		wantField(t, name, cs.Validate(), c.field)
	}
	ch, err := NormalizeChange(DNSChange{Op: DNSUpsert, Name: "WWW", Type: RecordAAAA, Values: []string{"2001:DB8::1"}}, "example.com", true)
	if err != nil || ch.Name != "www" || ch.Values[0] != "2001:db8::1" {
		t.Errorf("normalize change: %v %+v", err, ch)
	}
	if _, err := NormalizeChange(DNSChange{Op: DNSDelete, Name: "x.example.org.", Type: RecordA}, "example.com", true); err == nil {
		t.Error("delete outside the domain accepted")
	}
}

func TestDNSImportRequestValidate(t *testing.T) {
	for name, c := range map[string]struct {
		r     DNSImportRequest
		field string
	}{
		"zonefile":          {DNSImportRequest{Source: ImportZoneFile, Content: "@ 300 IN A 192.0.2.1\n"}, ""},
		"empty":             {DNSImportRequest{Source: ImportZoneFile}, "content"},
		"too big":           {DNSImportRequest{Source: ImportZoneFile, Content: strings.Repeat("x", MaxZoneFileBytes+1)}, "content"},
		"zonefile provider": {DNSImportRequest{Source: ImportZoneFile, Content: "x", ProviderID: fixedID(PrefixDNSProvider, 1)}, "provider_id"},
		"provider":          {DNSImportRequest{Source: ImportProvider, ProviderID: fixedID(PrefixDNSProvider, 1), Mode: ImportMerge}, ""},
		"provider no id":    {DNSImportRequest{Source: ImportProvider}, "provider_id"},
		"provider content":  {DNSImportRequest{Source: ImportProvider, ProviderID: fixedID(PrefixDNSProvider, 1), Content: "x"}, "content"},
		"source":            {DNSImportRequest{Source: "axfr"}, "source"},
		"mode":              {DNSImportRequest{Source: ImportZoneFile, Content: "x", Mode: "sync"}, "mode"},
	} {
		c.r.Schema = SchemaDNSImportRequest
		wantField(t, name, c.r.Validate(), c.field)
	}
}

func TestNameserverZoneValidate(t *testing.T) {
	if err := sampleNameserverZone().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mut   func(*NameserverZone)
		field string
	}{
		"serial":     {func(z *NameserverZone) { z.Serial = 0 }, "serial"},
		"unresolved": {func(z *NameserverZone) { z.SOA.Refresh = 0 }, "soa"},
		"no ns":      {func(z *NameserverZone) { z.Nameservers = nil }, "nameservers"},
		"ttl 0":      {func(z *NameserverZone) { z.RecordSets[1].TTL = 0 }, "record_sets[1].ttl"},
		"uncanonical": {func(z *NameserverZone) {
			z.RecordSets[1].Values = []string{"20 mail2.example.com", "10 mail.example.com"}
		}, "record_sets[1]"},
		"bad value": {func(z *NameserverZone) { z.RecordSets[3].Values = []string{"300.1.1.1"} }, "record_sets[3].values[0]"},
		"cname clash": {func(z *NameserverZone) {
			z.RecordSets = append(z.RecordSets, NameserverRecordSet{Name: "*.cdn", Type: RecordTXT, TTL: 60, Values: []string{"x"}})
		}, "record_sets[7].type"},
		"apex ns":   {func(z *NameserverZone) { z.RecordSets[4].Name = "@" }, "record_sets[4].type"},
		"domain id": {func(z *NameserverZone) { z.DomainID = fixedID(PrefixDNSProvider, 1) }, "domain_id"},
	} {
		z := sampleNameserverZone()
		c.mut(z)
		wantField(t, name, z.Validate(), c.field)
	}
	b, _ := json.Marshal(sampleNameserverZone())
	if d := NameserverZoneDigest(b); !ValidSHA256Hex(d) {
		t.Error("digest form")
	}
}

func TestNodeNameserverAndReport(t *testing.T) {
	for name, c := range map[string]struct {
		mut   func(*ClusterSnapshot)
		field string
	}{
		"ok":       {func(*ClusterSnapshot) {}, ""},
		"listen":   {func(s *ClusterSnapshot) { s.Nameserver.Listen = "53" }, "nameserver.listen"},
		"name":     {func(s *ClusterSnapshot) { s.Nameserver.PublicName = "NS1.example.com" }, "nameserver.public_name"},
		"sha":      {func(s *ClusterSnapshot) { s.Nameserver.Domains[0].SHA256 = "x" }, "nameserver.domains[0].sha256"},
		"size":     {func(s *ClusterSnapshot) { s.Nameserver.Domains[0].Size = MaxNameserverZoneSize + 1 }, "nameserver.domains[0].size"},
		"unsorted": {func(s *ClusterSnapshot) { s.Nameserver.Domains = append(s.Nameserver.Domains, s.Nameserver.Domains[0]) }, "nameserver.domains[1].id"},
	} {
		s := nameserverSnapshot()
		c.mut(s)
		wantField(t, name, s.Validate(), c.field)
	}
	for name, c := range map[string]struct {
		mut   func(*NameserverReport)
		field string
	}{
		"ok":             {func(*NameserverReport) {}, ""},
		"future feature": {func(r *NameserverReport) { r.Features = append(r.Features, "dnssec_signing") }, ""},
		"bad feature":    {func(r *NameserverReport) { r.Features = []string{"Name Server"} }, "nameserver.features[0]"},
		"dup feature":    {func(r *NameserverReport) { r.Features = []string{"alias", "alias"} }, "nameserver.features[1]"},
		"domain":         {func(r *NameserverReport) { r.Domains[1].ID = r.Domains[0].ID }, "nameserver.domains[1].id"},
		"state":          {func(r *NameserverReport) { r.Domains[0].State = "Serving!" }, "nameserver.domains[0].state"},
		"error":          {func(r *NameserverReport) { r.LastError = strings.Repeat("x", 600) }, "nameserver.last_error"},
	} {
		hb := nameserverHeartbeat()
		c.mut(hb.Nameserver)
		wantField(t, name, hb.Validate(), c.field)
	}
	if !sampleNameserverReport().Has(FeatureDNSAlias) || (*NameserverReport)(nil).Has(FeatureNameserver) {
		t.Error("Has")
	}
}

func TestNameserverSettingKeys(t *testing.T) {
	keys := NameserverSettingKeys()
	if len(keys) != 3 {
		t.Fatalf("%d keys", len(keys))
	}
	for _, k := range keys {
		if !IsNameserverKey(k.Key) || k.Scope != SettingsScopeNode || k.Section != SettingsSectionNameserver {
			t.Errorf("key %+v", k)
		}
		if _, err := k.CheckValue(k.Default); err != nil {
			t.Errorf("%s default: %v", k.Key, err)
		}
		// In the catalog since card D2, together with the stripping from
		// node_settings (see TestNameserverKeysBreakOldNodes).
		if _, ok := NodeValueKeys()[k.Key]; !ok {
			t.Errorf("%s is not a node key", k.Key)
		}
		res := NodeResolution{Values: map[string]json.RawMessage{k.Key: k.Default}}
		if d := res.Delivery(); d != nil {
			t.Errorf("%s delivered in node_settings: %v", k.Key, d.Values)
		}
	}
	for _, c := range []struct {
		key, in, want string
		ok            bool
	}{
		{NodeKeyNameserverEnabled, `true`, `true`, true},
		{NodeKeyNameserverEnabled, `"yes"`, "", false},
		{NodeKeyNameserverPublicName, `"NS1.Example.COM."`, `"ns1.example.com"`, true},
		{NodeKeyNameserverPublicName, `""`, `""`, true},
		{NodeKeyNameserverPublicName, `"localhost"`, "", false},
		{NodeKeyNameserverListen, `"0.0.0.0:53"`, `"0.0.0.0:53"`, true},
		{NodeKeyNameserverListen, `":5353"`, `":5353"`, true},
		{NodeKeyNameserverListen, `"53"`, "", false},
		{"nameserver.other", `1`, "", false},
	} {
		got, err := CheckNameserverValue(c.key, json.RawMessage(c.in))
		if (err == nil) != c.ok || (c.ok && string(got) != c.want) {
			t.Errorf("%s %s = %s, %v", c.key, c.in, got, err)
		}
	}
}

func TestDNSProviderKindEridian(t *testing.T) {
	req := func() DNSProviderRequest {
		return DNSProviderRequest{Schema: SchemaDNSProviderRequest, Name: "hosted", Kind: DNSEridian, Zones: []string{"example.com"}}
	}
	if !DNSEridianBuilt {
		t.Fatal("card D4 builds kind eridian")
	}
	// The flag still guards the kind (a build may turn it off).
	DNSEridianBuilt = false
	r := req()
	if err := r.Validate(); CodeOf(err) != CodeFailedPrecondition {
		t.Fatalf("flag off: %v", err)
	}
	if DNSEridian.Valid() || DNSEridian.Known() || DNSEridian.NeedsCredential() || !DNSCloudflare.NeedsCredential() || slices.Contains(DNSProviderKinds(), DNSEridian) {
		t.Error("kind predicates")
	}
	if slices.ContainsFunc(DNSKinds().Kinds, func(k DNSProviderKindInfo) bool { return k.Kind == DNSEridian }) {
		t.Error("catalog lists eridian with the flag off")
	}
	DNSEridianBuilt = true
	l := DNSKinds()
	i := slices.IndexFunc(l.Kinds, func(k DNSProviderKindInfo) bool { return k.Kind == DNSEridian })
	if i < 0 || l.Kinds[i].CredentialKind != "" || len(l.Kinds[i].CredentialFields) != 0 || l.Kinds[i].CredentialFields == nil || l.Kinds[0].CredentialKind != "dns.cloudflare" {
		t.Fatalf("catalog: %+v", l.Kinds)
	}
	for name, c := range map[string]struct {
		mut   func(*DNSProviderRequest)
		field string
	}{
		"ok":          {func(*DNSProviderRequest) {}, ""},
		"auth_ref":    {func(r *DNSProviderRequest) { r.AuthRef = fixedID(PrefixStoredCredential, 1) }, "auth_ref"},
		"nameservers": {func(r *DNSProviderRequest) { r.Nameservers = []string{"192.0.2.1:53"} }, "nameservers"},
		"settings":    {func(r *DNSProviderRequest) { r.Settings.Project = "p" }, "settings.project"},
		"zones":       {func(r *DNSProviderRequest) { r.Zones = nil }, "zones"},
	} {
		r := req()
		c.mut(&r)
		wantField(t, name, r.Validate(), c.field)
	}
	if !DNSEridian.Known() {
		t.Error("Known after D4")
	}
	// The other kinds still need their credential.
	cf := DNSProviderRequest{Schema: SchemaDNSProviderRequest, Name: "cf", Kind: DNSCloudflare, Zones: []string{"example.com"}}
	wantField(t, "cloudflare", cf.Validate(), "auth_ref")
}

func TestReachRoleDNS(t *testing.T) {
	if !ReachRoleDNS.Valid() || ReachRoles[len(ReachRoles)-1] != ReachRoleDNS {
		t.Error("reach role dns")
	}
}

// ---- compatibility with releases that do not know the nameserver ----

// TestOldDecodersReadNameserverDocuments: the decoders of release 1.1.14
// (contract v46) and 1.2.1 (v47) read a v48 snapshot, sent to them or left
// on their disk, and a v48 heartbeat without an error; the nameserver field
// is simply not seen.
func TestOldDecodersReadNameserverDocuments(t *testing.T) {
	snap := nameserverSnapshot()
	indented, _ := json.MarshalIndent(snap, "", "  ")
	resp, _ := json.Marshal(ControlResponse{Schema: SchemaControl, NodeID: snap.NodeID, ControllerBoot: "boot-0001", Revision: snap.Revision,
		Snapshot: snap, HeartbeatSeconds: 1, StaleAfterSeconds: 2})
	hb, _ := json.Marshal(nameserverHeartbeat())
	for _, c := range []struct {
		name   string
		decode func(b []byte, schema string) error
	}{
		{"v46", func(b []byte, schema string) error {
			switch schema {
			case SchemaClusterSnapshot:
				return v46.Decode(b, schema, &v46.ClusterSnapshot{})
			case SchemaControl:
				return v46.Decode(b, schema, &v46.ControlResponse{})
			}
			return v46.Decode(b, schema, &v46.Heartbeat{})
		}},
		{"v47", func(b []byte, schema string) error {
			switch schema {
			case SchemaClusterSnapshot:
				return v47.Decode(b, schema, &v47.ClusterSnapshot{})
			case SchemaControl:
				return v47.Decode(b, schema, &v47.ControlResponse{})
			}
			return v47.Decode(b, schema, &v47.Heartbeat{})
		}},
	} {
		if err := c.decode(indented, SchemaClusterSnapshot); err != nil {
			t.Errorf("%s: stored snapshot: %v", c.name, err)
		}
		if err := c.decode(resp, SchemaControl); err != nil {
			t.Errorf("%s: control response: %v", c.name, err)
		}
		if err := c.decode(hb, SchemaHeartbeat); err != nil {
			t.Errorf("%s: heartbeat: %v", c.name, err)
		}
	}
	// v47 really is 1.2.1: it reads the v47 golden snapshot of edge features.
	var back v47.ClusterSnapshot
	b, _ := json.Marshal(featureSnapshot())
	if err := v47.Decode(b, SchemaClusterSnapshot, &back); err != nil || len(back.Services) != 5 {
		t.Errorf("v47 decoder on a v47 snapshot: %v, %d services", err, len(back.Services))
	}
}

// TestNameserverKeysBreakOldNodes is why nameserver settings never travel in
// node_settings: a node of release 1.2.1 refuses the whole snapshot.
func TestNameserverKeysBreakOldNodes(t *testing.T) {
	snap := sampleSnapshot()
	snap.NodeSettings = &NodeSettingsDelivery{Values: map[string]json.RawMessage{NodeKeyNameserverEnabled: json.RawMessage(`true`)}}
	b, _ := json.Marshal(snap)
	if err := v47.Decode(b, SchemaClusterSnapshot, &v47.ClusterSnapshot{}); err == nil {
		t.Fatal("1.2.1 accepted an unknown node key; the stripping rule could be relaxed")
	}
}
