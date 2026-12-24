package v1

import (
	"slices"
	"testing"
)

// TestDNSAnswerGolden covers the addition of card D6 (dns_answers.go).
func TestDNSAnswerGolden(t *testing.T) {
	doc := &DNSAnswerCheck{Schema: SchemaDNSAnswerCheck, DomainID: fixedID(PrefixDNSDomain, 41), Domain: "example.com",
		Name: "www", Type: RecordA, CheckedAt: t0, Expected: []string{"192.0.2.1"},
		Servers: []DNSServerAnswer{
			{Name: "ns1.example.com", NodeID: fixedID(PrefixNode, 1), NodeName: "eu-01", Address: "192.0.2.53", State: AnswerMatch, Values: []string{"192.0.2.1"}, Millis: 12},
			{Name: "ns2.example.com", NodeID: fixedID(PrefixNode, 2), NodeName: "us-01", Address: "198.51.100.53", State: AnswerDifferent, Values: []string{"192.0.2.9"}, Millis: 80},
			{Name: "ns3.example.com", NodeID: fixedID(PrefixNode, 3), NodeName: "office", State: AnswerUnreachable, Error: "no public address"},
		}}
	checkGolden(t, "dns_answer_check.json", SchemaDNSAnswerCheck, doc, func() any { return &DNSAnswerCheck{} })
	if !slices.Contains(Schemas, SchemaDNSAnswerCheck) {
		t.Error("schema not listed")
	}
}
