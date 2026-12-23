package v1

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestUnknownFieldsInDuplicates: encoding/json merges a repeated object, so
// a field hidden in the first copy counts as well.
func TestUnknownFieldsInDuplicates(t *testing.T) {
	body := `{"access":{"deny_ip":1,"deny_ips":["192.0.2.1"]},"access":{"x":1},"ACCESS":{"y":2},"rules":[{"a":1}],"rules":[{"b":1}]}`
	want := []string{"ACCESS.y", "access.deny_ip", "access.x", "rules[0].a", "rules[0].b"}
	if got := UnknownFields([]byte(body), &ServiceRequest{}); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestAllUnknownFieldsIsNotCut(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"spec":{`)
	for i := range 300 {
		fmt.Fprintf(&b, `"a%03d":1,`, i)
	}
	b.WriteString(`"deny_ips":[]}}`)
	all := AllUnknownFields([]byte(b.String()), &ServiceDraftRequest{})
	if len(all) != 301 || CheckMisnamed(all, "spec.") == nil {
		t.Errorf("%d fields, misnamed: %v", len(all), CheckMisnamed(all, "spec."))
	}
	if cut := UnknownFields([]byte(b.String()), &ServiceDraftRequest{}); len(cut) != MaxUnknownFields+1 {
		t.Errorf("reported %d", len(cut))
	}
}
