package dnsports

import "fmt"

// Manual firewall steps for nameservers Eridian does not manage (servers
// enrolled by hand, or cloud servers in a Shared VPC or behind a firewall
// the adapter may not change). The console and MCP show them with a port
// check failure; docs/nameserver-servers.md repeats them.

// ManualSteps returns the ordered steps that open UDP and TCP port on a
// server of platform ("linux", "windows"; "" = both).
func ManualSteps(platform string, port int) []string {
	if port <= 0 {
		port = 53
	}
	linux := []string{
		fmt.Sprintf("Allow inbound UDP %d and TCP %d from anywhere in the network firewall in front of the server (cloud security group, router or hosting panel).", port, port),
		fmt.Sprintf("firewalld: firewall-cmd --permanent --add-port=%d/udp --add-port=%d/tcp && firewall-cmd --reload", port, port),
		fmt.Sprintf("ufw: ufw allow %d/udp && ufw allow %d/tcp", port, port),
		fmt.Sprintf("nftables: nft add rule inet filter input udp dport %d accept && nft add rule inet filter input tcp dport %d accept", port, port),
		"If systemd-resolved runs, set nameserver.listen to the server's public address, or set DNSStubListener=no in /etc/systemd/resolved.conf and restart systemd-resolved.",
	}
	windows := []string{
		fmt.Sprintf("Allow inbound UDP %d and TCP %d from anywhere in the network firewall in front of the server.", port, port),
		fmt.Sprintf("Windows Firewall (the Eridian installer adds these rules for eridian.exe): New-NetFirewallRule -Name eridian-dns-udp -DisplayName 'Eridian nameserver (UDP %d)' -Direction Inbound -Protocol UDP -LocalPort %d -Action Allow; New-NetFirewallRule -Name eridian-dns-tcp -DisplayName 'Eridian nameserver (TCP %d)' -Direction Inbound -Protocol TCP -LocalPort %d -Action Allow", port, port, port, port),
		"If the DNS Server role or Internet Connection Sharing holds the port, set nameserver.listen to the server's public address or stop that service.",
	}
	switch platform {
	case "linux":
		return linux
	case "windows":
		return windows
	}
	return append(linux, windows[1:]...)
}
