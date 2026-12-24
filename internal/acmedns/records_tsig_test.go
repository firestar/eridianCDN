package acmedns_test

import (
	"fmt"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
)

// TestRFC2136TransferTSIG: zone transfer replies are TSIG-verified (RFC
// 8945 5.3.1): multi-message answers with unsigned messages in between
// are accepted; a forged first or last message, an unsigned last message,
// a reply signed with another key, an unsigned answer and too many
// unsigned messages in a row are refused, never fall back to reading by
// name, and never show the secret.
func TestRFC2136TransferTSIG(t *testing.T) {
	f := newFixture(t)
	p := f.kindProvider(apiv1.DNSRFC2136)
	ctx := f.ctx
	for i := range 12 {
		f.dns.SetRecord(fmt.Sprintf("h%02d.example.com", i), "A", 300, fmt.Sprintf("192.0.2.%d", i+1))
	}
	list := func() (acmedns.ZoneRecords, error) {
		return f.svc.ListRecords(ctx, p.ID, "example.com", acmedns.ListOptions{})
	}

	zr, err := list()
	if err != nil || findSet(zr.Sets, "h11", "A") == nil {
		t.Fatalf("signed single-message transfer: %v", err)
	}
	f.dns.SetPageSize(1)
	f.dns.SetTransferSigning(dnstest.TransferSigning{Every: 4})
	zr, err = list()
	if err != nil || findSet(zr.Sets, "h00", "A") == nil || findSet(zr.Sets, "h11", "A") == nil {
		t.Fatalf("multi-message transfer, every 4th signed: %v", err)
	}

	for _, forge := range []string{"first", "last", "unsigned_last", "wrong_key", "unsigned"} {
		t.Run(forge, func(t *testing.T) {
			f.dns.SetTransferSigning(dnstest.TransferSigning{Every: 3, Forge: forge})
			_, err := list()
			if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "TSIG verification") {
				t.Fatalf("forged transfer (%s) accepted or misreported: %v", forge, err)
			}
			if s := secretsIn(f.dns, err.Error()); len(s) > 0 {
				t.Fatalf("secret in message: %v", err)
			}
			if ae, ok := err.(*apiv1.Error); ok && ae.Details["reason"] == apiv1.WarnTransferRefused {
				t.Fatalf("forged transfer reported as refused: %v", err)
			}
			// No by-name fallback: a forged transfer stops the preview.
			_, err = f.svc.PreviewChanges(ctx, p.ID, "example.com", changeSet(upsert("h01", "A", 300, "", "192.0.2.99")))
			if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
				t.Fatalf("preview over a forged transfer: %v", err)
			}
		})
	}

	// More than 99 unsigned messages in a row.
	for i := 12; i < 110; i++ {
		f.dns.SetRecord(fmt.Sprintf("h%03d.example.com", i), "A", 300, "192.0.2.200")
	}
	f.dns.SetTransferSigning(dnstest.TransferSigning{Every: 1000})
	if _, err := list(); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "in a row") {
		t.Fatalf("too many unsigned messages: %v", err)
	}
	f.dns.SetTransferSigning(dnstest.TransferSigning{Every: 50})
	if zr, err := list(); err != nil || findSet(zr.Sets, "h109", "A") == nil {
		t.Fatalf("every 50th signed: %v", err)
	}
}

// TestParseTSIG: a TSIG record must be the last record of a message.
func TestParseTSIG(t *testing.T) {
	if _, ok, err := acmedns.ParseTSIG([]byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); ok || err != nil {
		t.Fatalf("empty message: %v %v", ok, err)
	}
	if _, _, err := acmedns.ParseTSIG([]byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}); err == nil {
		t.Fatal("ARCOUNT 1 without a record accepted")
	}
}
