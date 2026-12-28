package v1

import (
	"encoding/json"
	"slices"
	"testing"

	v49 "eridian/api/v1/testdata/v49"
)

// Automatic nameserver names (contract v50).

func sampleAutoNameserverList() *DNSNameserverList {
	report := sampleNameserverReport()
	return &DNSNameserverList{Schema: SchemaDNSNameserverList, NameserverDomainID: fixedID(PrefixDNSDomain, 40), NameserverDomainName: "example.com",
		Items: []DNSNameserver{
			{NodeID: fixedID(PrefixNode, 1), NodeName: "sfo-edge-01", Version: "1.5.0", Supported: true, Enabled: true, PublicName: "ns1.example.com",
				Listen: ":53", Addresses: []string{"192.0.2.53"}, DomainIDs: []string{fixedID(PrefixDNSDomain, 40)}, Report: report, ReportedAt: &t0,
				PublicNameSource: NameSourceAuto, Number: 1, RecordState: NSRecordInSync},
			{NodeID: fixedID(PrefixNode, 2), NodeName: "fra-edge-01", Version: "1.5.0", Supported: true, Enabled: true, PublicName: "ns2.example.com",
				Listen: ":53", Addresses: []string{"198.51.100.53"},
				Problems:         []string{"ns2.example.com already has other records (A 203.0.113.7), which Eridian does not overwrite: take them over or delete them"},
				PublicNameSource: NameSourceAuto, Number: 2, RecordState: NSRecordClash,
				RecordError: "ns2.example.com already has other records (A 203.0.113.7), which Eridian does not overwrite: take them over or delete them",
				RecordFound: []NameserverFoundRecord{{Type: RecordA, Values: []string{"203.0.113.7"}, Owner: OwnerUser}}, CanTakeOver: true},
			{NodeID: fixedID(PrefixNode, 3), NodeName: "ams-edge-01", Version: "1.5.0", Supported: true, Enabled: true, PublicName: "dns.example.net",
				Listen: ":53", Addresses: []string{"203.0.113.53"}, PublicNameSource: NameSourceManual},
		}}
}

func TestAutoNameserverGolden(t *testing.T) {
	checkGolden(t, "dns_nameserver_list_auto.json", SchemaDNSNameserverList, sampleAutoNameserverList(), func() any { return &DNSNameserverList{} })
}

// TestRelease143ReadsAutoNames: release 1.4.3 (contract v49) reads the new
// nameserver list, a record list with owner nameserver and the settings
// catalog, and a node of that release takes an automatic name in its
// snapshot like a typed one.
func TestRelease143ReadsAutoNames(t *testing.T) {
	b, _ := json.Marshal(sampleAutoNameserverList())
	var l v49.DNSNameserverList
	if err := v49.Decode(b, SchemaDNSNameserverList, &l); err != nil || len(l.Items) != 3 || l.Items[0].PublicName != "ns1.example.com" {
		t.Fatalf("nameserver list: %v %+v", err, l)
	}
	rl := sampleRecordList()
	rl.Items = append(rl.Items, DNSRecordSet{Name: "ns1", Type: RecordA, Values: []string{"192.0.2.53"}, Owner: OwnerNameserver, OwnerRef: fixedID(PrefixNode, 1)})
	b, _ = json.Marshal(rl)
	var old v49.DNSRecordList
	if err := v49.Decode(b, SchemaDNSRecordList, &old); err != nil || string(old.Items[len(old.Items)-1].Owner) != "nameserver" {
		t.Fatalf("record list: %v", err)
	}
	if old.Items[len(old.Items)-1].Owner.Editable() {
		t.Fatal("1.4.3 takes a nameserver record for a user's")
	}
	b, _ = json.Marshal(SettingsCatalog{Schema: SchemaSettingsCatalog, Sections: SettingSections(), Keys: ClusterSettingKeys()})
	var cat v49.SettingsCatalog
	if err := v49.Decode(b, SchemaSettingsCatalog, &cat); err != nil || len(cat.Keys) != len(ClusterSettingKeys()) {
		t.Fatalf("catalog: %v", err)
	}
	b, _ = json.Marshal(nameserverSnapshot())
	var snap v49.ClusterSnapshot
	if err := v49.Decode(b, SchemaClusterSnapshot, &snap); err != nil || snap.Nameserver == nil || snap.Nameserver.PublicName != "ns1.example.com" {
		t.Fatalf("snapshot: %v", err)
	}
}

func TestNameserverNumber(t *testing.T) {
	for name, want := range map[string]int{"ns1.example.com": 1, "ns42.example.com": 42, "ns0.example.com": 0, "ns01.example.com": 0, "ns+1.example.com": 0,
		"ns.example.com": 0, "ns1.sub.example.com": 0, "ns1.example.net": 0, "example.com": 0, "": 0, "ns-1.example.com": 0, "ns100000.example.com": 0,
		"ns99999999999999999999.example.com": 0} {
		if got := NameserverNumber(name, "example.com"); got != want {
			t.Errorf("%q: %d, want %d", name, got, want)
		}
	}
	if n := AutoNameserverName(7, "example.com"); n != "ns7.example.com" || NameserverNumber(n, "example.com") != 7 {
		t.Error(n)
	}
}

func TestNameserverDomainKey(t *testing.T) {
	k, ok := KeyIndex(ClusterSettingKeys())[SettingDNSNameserverDomain]
	if !ok || k.Ref != SettingRefDNSDomain || k.Type != SettingString || k.Scope != SettingsScopeCluster || k.Reauth || string(k.Default) != `""` {
		t.Fatalf("key %+v", k)
	}
	if !slices.ContainsFunc(SettingSections(), func(s SettingSection) bool { return s.ID == k.Section }) {
		t.Fatalf("section %q is not listed", k.Section)
	}
	id := fixedID(PrefixDNSDomain, 40)
	for in, ok := range map[string]bool{`""`: true, `"` + id + `"`: true, `"example.com"`: false, `"` + fixedID(PrefixNode, 1) + `"`: false, `1`: false} {
		if _, err := k.CheckValue(json.RawMessage(in)); (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
	}
}
