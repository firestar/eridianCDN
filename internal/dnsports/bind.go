package dnsports

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"strings"
	"syscall"
)

// Listener failures (contract v48 sections 7.7 and 12). The nameserver
// engine (card D1) wraps the error of opening nameserver.listen with
// BindError and reports its text as NameserverReport.last_error; the
// controller turns such a last_error into a console problem with
// ProblemFromLastError. Both sides match on the same phrases, so a node
// and a controller of the same release always agree.

// Phrases BindError puts into its message and ProblemFromLastError looks
// for.
const (
	phraseInUse      = "address already in use"
	phrasePermission = "permission denied"
)

// BindErrorKind classifies a listener failure.
type BindErrorKind string

const (
	BindInUse      BindErrorKind = "in_use"     // another program holds the port
	BindPermission BindErrorKind = "permission" // the process may not bind ports below 1024
	BindOther      BindErrorKind = "other"
)

// Classify returns the kind of a listen error. Linux and macOS report
// EADDRINUSE and EACCES; Windows reports WSAEADDRINUSE (10048) for a port
// in use and WSAEACCES (10013) for a port another program holds
// exclusively or that lies in an excluded port range (both are conflicts:
// Windows services may bind 53 without extra rights).
func Classify(err error) BindErrorKind {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch uintptr(errno) {
		case 10048:
			return BindInUse
		case 10013:
			return BindInUse
		}
	}
	switch {
	case errors.Is(err, syscall.EADDRINUSE), strings.Contains(msg, phraseInUse),
		strings.Contains(msg, "only one usage of each socket address"):
		return BindInUse
	case strings.Contains(msg, "forbidden by its access permissions"):
		return BindInUse
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, fs.ErrPermission),
		strings.Contains(msg, phrasePermission):
		return BindPermission
	}
	return BindOther
}

// BindError wraps err (from opening the nameserver's UDP or TCP listener
// on listen, network "udp" or "tcp") with what to do about it. The message
// starts with "listen <network> <listen>: " and keeps err's own text.
// holders, when known (Holders), name the local addresses already bound
// to the port.
func BindError(network, listen string, err error, holders ...string) error {
	if err == nil {
		return nil
	}
	return &bindError{network: network, listen: listen, err: err, holders: holders}
}

type bindError struct {
	network, listen string
	err             error
	holders         []string
}

func (e *bindError) Unwrap() error { return e.err }

func (e *bindError) Error() string {
	base := e.err.Error()
	// net.OpError already says "listen udp :53: ..."; keep one prefix.
	if !strings.HasPrefix(base, "listen ") {
		base = "listen " + e.network + " " + e.listen + ": " + base
	}
	switch Classify(e.err) {
	case BindInUse:
		if !strings.Contains(strings.ToLower(base), phraseInUse) {
			base += " (" + phraseInUse + ")"
		}
		who := "another DNS service (often systemd-resolved, bind or dnsmasq)"
		if len(e.holders) > 0 {
			who = "another DNS service on " + strings.Join(e.holders, ", ") + " (" + guessHolder(e.holders) + ")"
		}
		return base + ": " + who + " holds port " + portOf(e.listen) + "; " + inUseAdvice(e.listen)
	case BindPermission:
		if !strings.Contains(strings.ToLower(base), phrasePermission) {
			base += " (" + phrasePermission + ")"
		}
		return base + ": binding a port below 1024 needs CAP_NET_BIND_SERVICE; the eridian.service unit grants it from Eridian 1.3.0 on (update the package, run `systemctl daemon-reload` and restart, and remove drop-ins that clear AmbientCapabilities or CapabilityBoundingSet)"
	}
	return base
}

func inUseAdvice(listen string) string {
	return "set nameserver.listen to the server's public address (such as 203.0.113.5:" + portOf(listen) +
		") or turn off the other service's listener (systemd-resolved: DNSStubListener=no in /etc/systemd/resolved.conf, then restart systemd-resolved)"
}

func portOf(listen string) string {
	if _, p, err := net.SplitHostPort(listen); err == nil && p != "" {
		return p
	}
	return "53"
}

// guessHolder names the likely program from the addresses it holds.
func guessHolder(addrs []string) string {
	for _, a := range addrs {
		h, _, _ := net.SplitHostPort(a)
		if h == "127.0.0.53" || h == "127.0.0.54" {
			return "the systemd-resolved stub listener"
		}
	}
	for _, a := range addrs {
		h, _, _ := net.SplitHostPort(a)
		if h == "127.0.0.1" || h == "::1" {
			return "a local resolver such as dnsmasq or unbound"
		}
	}
	return "a DNS server such as bind (named) or dnsmasq"
}

// ProblemFromLastError turns a nameserver report's last_error into the
// console problem of contract section 12 ("" when it is not a listener
// failure).
func ProblemFromLastError(lastError string) string {
	l := strings.ToLower(lastError)
	if !strings.Contains(l, "listen") {
		return ""
	}
	switch {
	case strings.Contains(l, phraseInUse), strings.Contains(l, "only one usage of each socket address"),
		strings.Contains(l, "forbidden by its access permissions"):
		return "another DNS service (often systemd-resolved) holds port 53: set nameserver.listen to the public address (such as 203.0.113.5:53) or turn off its stub listener"
	case strings.Contains(l, phrasePermission):
		return "the server may not bind port 53: the eridian.service unit of Eridian 1.3.0 grants CAP_NET_BIND_SERVICE; update the package and restart the service (a drop-in clearing AmbientCapabilities keeps it from working)"
	}
	return ""
}

// CheckBind opens and closes UDP and TCP listeners on listen, as the
// nameserver would, and returns the first failure wrapped with BindError.
// It is the self-test operators and the package checks run before
// turning a nameserver on.
func CheckBind(ctx context.Context, listen string) error {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp", listen)
	if err != nil {
		return BindError("udp", listen, err, Holders(portNumber(listen))...)
	}
	defer pc.Close()
	// TCP on the same port the UDP socket got (listen may say port 0).
	addr := listen
	if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
		h, _, _ := net.SplitHostPort(listen)
		addr = net.JoinHostPort(h, fmt.Sprint(ua.Port))
	}
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return BindError("tcp", listen, err, Holders(portNumber(listen))...)
	}
	return l.Close()
}

func portNumber(listen string) int {
	var n int
	_, _ = fmt.Sscan(portOf(listen), &n)
	return n
}
