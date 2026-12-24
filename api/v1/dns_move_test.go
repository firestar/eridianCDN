package v1

import (
	"slices"
	"testing"
)

// TestDNSMoveGolden covers the additions of card D2 (dns_move.go).
func TestDNSMoveGolden(t *testing.T) {
	doc := &DNSMoveCheck{Schema: SchemaDNSMoveCheck, DomainID: fixedID(PrefixDNSDomain, 40), Domain: "example.com", CheckedAt: t0,
		CurrentNS: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}, EridianNS: "ns1.example.net", Same: 1, Differing: 2,
		Records: []DNSMoveRecord{
			{Name: "www", Type: RecordA, State: MoveSame, Current: []string{"192.0.2.1"}, Eridian: []string{"192.0.2.1"}},
			{Name: "@", Type: RecordMX, State: MoveOnlyCurrent, Current: []string{"10 mail.example.com"}},
			{Name: "@", Type: RecordTXT, State: MoveError, Error: "timeout"},
		}}
	checkGolden(t, "dns_move_check.json", SchemaDNSMoveCheck, doc, func() any { return &DNSMoveCheck{} })
	if !slices.Contains(Schemas, SchemaDNSMoveCheck) {
		t.Error("schema not listed")
	}
	imp := sampleChangeSet()
	imp.Kind = ChangeKindImport
	if err := imp.Validate(); err != nil {
		t.Error(err)
	}
	imp.UndoOf = 3
	if CodeOf(imp.Validate()) != CodeInvalidArgument {
		t.Error("import with undo_of accepted")
	}
	imp.UndoOf, imp.Kind = 0, "other"
	if CodeOf(imp.Validate()) != CodeInvalidArgument {
		t.Error("unknown kind accepted")
	}
}
