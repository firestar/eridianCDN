package mcpdns

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestEnablePortWarningHostFirewall (card B11 gap): enabling the
// nameserver on a server filtered only by Eridian's nftables says there is
// no cloud rule to change and points at set_listen with its public
// address; other servers keep the open-port-53 warning.
func TestEnablePortWarningHostFirewall(t *testing.T) {
	w := enablePortWarning(apiv1.DNSNameserver{HostFirewall: apiv1.HostFirewallEridian, Addresses: []string{"198.51.100.7"}})
	for _, want := range []string{"no cloud security group to change", "nftables", "127.0.0.53:53", "nameserver.listen", "listen=198.51.100.7:53"} {
		if !strings.Contains(w, want) {
			t.Fatalf("missing %q: %s", want, w)
		}
	}
	if w := enablePortWarning(apiv1.DNSNameserver{HostFirewall: apiv1.HostFirewallEridian, Addresses: []string{"2001:db8::7"}}); !strings.Contains(w, "[2001:db8::7]:53") {
		t.Fatalf("ipv6: %s", w)
	}
	for _, hf := range []string{"", "ufw", apiv1.HostFirewallNone} {
		if w := enablePortWarning(apiv1.DNSNameserver{HostFirewall: hf}); !strings.Contains(w, "must be open to the internet") {
			t.Fatalf("%q: %s", hf, w)
		}
	}
}
