package aws

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// TestRequiredPermissionsMatchValidate: with every listed action denied,
// Validate reports every RequiredPermissions entry, in order, as missing
// or (ec2:CreateTags, which cannot be told apart while RunInstances is
// refused) unverified, so the exported list (and the console guide
// checked against it) cannot drift from the probes.
func TestRequiredPermissionsMatchValidate(t *testing.T) {
	m := newMock(t)
	m.set(func(m *mockAWS) {
		for _, a := range RequiredPermissions() {
			_, op, _ := strings.Cut(a, ":")
			m.Denied[op] = true
		}
	})
	acc, err := m.provider().Validate(context.Background(), testCred(`,"regions":["us-east-1"]`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range RequiredPermissions() {
		if slices.Contains(acc.Missing, a) || slices.Contains(acc.Unverified, a) {
			got = append(got, a)
		}
	}
	if !slices.Equal(got, RequiredPermissions()) || !slices.Equal(acc.Unverified, []string{"ec2:CreateTags"}) ||
		len(acc.Missing)+len(acc.Unverified) != len(RequiredPermissions()) {
		t.Fatalf("missing %v, unverified %v, want %v", acc.Missing, acc.Unverified, RequiredPermissions())
	}
}
