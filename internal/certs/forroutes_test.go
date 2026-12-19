package certs

import (
	"testing"

	apiv1 "meridian/api/v1"
)

// TestForRoutes (card 13b): a lookup's routes add their certificates to
// the snapshot once each, sorted; unknown IDs are skipped.
func TestForRoutes(t *testing.T) {
	a, b, missing := "crt_a", "crt_b", "crt_z"
	d := &Delivery{certs: map[string]apiv1.NodeCertificate{a: {CertificateID: a}, b: {CertificateID: b}}}
	got := d.ForRoutes([]apiv1.NodeCertificate{{CertificateID: b}},
		[]apiv1.NodeRoute{{CertificateID: a}, {CertificateID: b}, {CertificateID: a}, {CertificateID: missing}, {}})
	if len(got) != 2 || got[0].CertificateID != a || got[1].CertificateID != b {
		t.Fatalf("ForRoutes = %+v", got)
	}
	var nilD *Delivery
	if got := nilD.ForRoutes(nil, []apiv1.NodeRoute{{CertificateID: a}}); got != nil {
		t.Fatalf("nil delivery: %+v", got)
	}
}
