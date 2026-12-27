package dnsports

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestDescribeHostFirewallEridian (B11 gap): a server filtered only by
// Eridian's nftables (OVHcloud without security group quota) gets no
// "cloud security group" advice; it is pointed at nameserver.listen.
func TestDescribeHostFirewallEridian(t *testing.T) {
	failed := []Result{{Address: Address{Kind: "public", Addr: "203.0.113.5:53"}, UDPErr: "timeout", TCPErr: "timeout"}}
	base := Target{NodeID: "node_a", Platform: "linux", Port: 53, Addresses: []Address{{Kind: "public", Addr: "203.0.113.5:53"}}}

	got := strings.Join(describe(base, failed), "\n")
	if !strings.Contains(got, "cloud security group") || strings.Contains(got, "nftables table inet eridian") {
		t.Fatalf("default advice: %s", got)
	}

	host := base
	host.HostFirewall = apiv1.HostFirewallEridian
	got = strings.Join(describe(host, failed), "\n")
	for _, want := range []string{"No cloud security group to change", "nftables table inet eridian", "nameserver.listen", "127.0.0.53:53", "dns_ports"} {
		if !strings.Contains(got, want) {
			t.Fatalf("host firewall advice lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "Allow inbound UDP") || strings.Contains(got, "ufw allow") {
		t.Fatalf("host firewall advice still has the manual steps: %s", got)
	}
	if got := strings.Join(HostFirewallSteps(5353), " "); !strings.Contains(got, "UDP 5353") || !strings.Contains(got, ":5353") {
		t.Fatalf("port: %s", got)
	}
}
