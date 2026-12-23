package cli

import (
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign"
)

// cmdSignURL makes a signed URL offline (contract v47 section 9.5). The key
// comes from a file or standard input: arguments are visible to every user
// of the machine.
func (a *App) cmdSignURL(args []string) int {
	fs := a.newFlags("sign-url")
	service := fs.String("service", "", "service ID (svc_...)")
	keyFile := fs.String("key-file", "", "file with the signing key as base64url text; - reads standard input")
	path := fs.String("path", "", "path with the service's prefix, not percent-encoded")
	folder := fs.Bool("prefix", false, "sign the folder --path (ending in /) and everything below it")
	query := fs.String("query", "", "query of the URL, percent-encoded, without ?")
	expiresIn := fs.Duration("expires-in", 0, "how long the link works, e.g. 1h")
	ip := fs.String("client-ip", "", "only this IPv4 address, or the /64 of this IPv6 address, may use the link")
	base := fs.String("base-url", "", "scheme and host to put in front, e.g. https://cdn.example.com (default: print path and query only)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return ExitUsage
	}
	usage := func(format string, v ...any) int {
		fmt.Fprintf(a.Stderr, "eridian sign-url: "+format+"\n", v...)
		return ExitUsage
	}
	if err := apiv1.ValidateID(*service, apiv1.PrefixService); err != nil {
		return usage("--service must be a service ID (svc_...)")
	}
	if *keyFile == "" {
		return usage("--key-file is required (- for standard input)")
	}
	if err := urlsign.CheckNewPath(*path, *folder); err != nil {
		return usage("--path: %v", err)
	}
	if err := urlsign.CheckNewQuery(*query); err != nil {
		return usage("--query: %v", err)
	}
	if *expiresIn < time.Second || *expiresIn > apiv1.MaxSignedLifetime*time.Second {
		return usage("--expires-in must be between 1s and one year")
	}
	l := urlsign.Link{ServiceID: *service, Expires: time.Now().Add(*expiresIn).Unix(), Prefix: *folder, Path: *path, Query: *query}
	if *ip != "" {
		addr, err := netip.ParseAddr(*ip)
		if err != nil || addr.Zone() != "" {
			return usage("--client-ip must be one IPv4 or IPv6 address")
		}
		l.IP = urlsign.CanonicalIP(addr)
	}
	prefix := strings.TrimSuffix(*base, "/")
	if prefix != "" {
		if u, err := url.Parse(prefix); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
			return usage("--base-url must be a scheme and host without a path")
		}
	}
	text, err := a.readKey(*keyFile)
	if err != nil {
		fmt.Fprintln(a.Stderr, "eridian sign-url: cannot read the key:", err)
		return ExitError
	}
	key, err := urlsign.ParseKey(text)
	if err != nil {
		fmt.Fprintln(a.Stderr, "eridian sign-url:", err)
		return ExitError
	}
	fmt.Fprintln(a.Stdout, prefix+l.Target(key))
	return ExitOK
}

func (a *App) readKey(file string) (string, error) {
	in := a.Stdin
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer f.Close()
		in = f
	} else if in == nil {
		in = os.Stdin
	}
	b, err := io.ReadAll(io.LimitReader(in, 4<<10))
	return string(b), err
}
