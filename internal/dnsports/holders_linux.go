//go:build linux

package dnsports

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
)

// procNet is where Holders reads the socket tables (tests replace it).
var procNet = "/proc/net"

// Holders lists the local addresses (host:port) bound to UDP port, or
// listening on TCP port, in the server's network namespace, from
// /proc/net/{udp,udp6,tcp,tcp6}. The tables are readable without
// privileges and also under the unit's ProtectProc=invisible. nil when
// none or unreadable.
func Holders(port int) []string {
	if port <= 0 {
		return nil
	}
	var out []string
	for _, f := range []string{"udp", "udp6", "tcp", "tcp6"} {
		for _, a := range readTable(procNet+"/"+f, port, strings.HasPrefix(f, "tcp")) {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// readTable parses one /proc/net table: "sl local_address rem_address st
// ...", addresses as hex IP (host byte order per 32-bit word) and hex
// port; TCP state 0A is LISTEN.
func readTable(path string, port int, tcp bool) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		if tcp && fields[3] != "0A" {
			continue
		}
		hostHex, portHex, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		var p int
		if _, err := fmt.Sscanf(portHex, "%X", &p); err != nil || p != port {
			continue
		}
		ip := parseProcIP(hostHex)
		if ip == nil {
			continue
		}
		out = append(out, net.JoinHostPort(ip.String(), fmt.Sprint(p)))
	}
	return out
}

func parseProcIP(s string) net.IP {
	b, err := hex.DecodeString(s)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil
	}
	// Each 32-bit word is in host (little-endian on amd64/arm64) order.
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}
