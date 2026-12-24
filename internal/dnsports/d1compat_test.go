package dnsports

import "testing"

// TestProblemFromD1LastError: the nameserver engine (card D1,
// internal/nameserver explain) reports listener failures as the net.OpError
// text plus advice; the controller must turn exactly those last_error texts
// into the console problems (contract section 12).
func TestProblemFromD1LastError(t *testing.T) {
	for msg, want := range map[string]string{
		"listen udp :53: bind: address already in use (systemd-resolved? another DNS service holds port 53: set nameserver.listen to this server's address, such as 203.0.113.5:53)": "another DNS service (often systemd-resolved) holds port 53",
		"listen tcp 0.0.0.0:53: bind: permission denied (ports below 1024 need CAP_NET_BIND_SERVICE or root)":                                                                        "CAP_NET_BIND_SERVICE",
		"listen udp :53: bind: Only one usage of each socket address (protocol/network address/port) is normally permitted. (another program holds the port)":                        "another DNS service",
	} {
		got := ProblemFromLastError(msg)
		if got == "" || !contains(got, want) {
			t.Errorf("%q -> %q, want it to mention %q", msg, got, want)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
