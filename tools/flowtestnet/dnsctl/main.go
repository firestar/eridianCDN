//go:build linux

// Command dnsctl is the controller of flow 19 (DNS) of flowtestnet: the
// real controller services (controller.ServicesExtra, what `eridian run`
// starts for the controller role) with two lab substitutions so nothing
// leaves 127.0.0.1:
//
//   - the DNS provider APIs (Cloudflare, ...) are the flow's mock
//     (internal/acmedns/dnstest) at $FLOW_DNS_PROVIDER_URL;
//
//   - the controller's outbound DNS checks (delegation, move check,
//     answers) use a resolver whose parent zone is the flow's fake parent
//     and whose public addresses map to loopback ports, read from the JSON
//     file $FLOW_DNS_MAP on every query:
//
//     {"parent": "127.0.0.1:7790", "ports": {"127.0.1.11:53": "127.0.0.1:7791"},
//     "hosts": {"ns1.nsflow.test": "127.0.1.11"}}
//
// A query to an address the file does not map fails (no real DNS).
//
//	dnsctl run --config controller.json
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"eridian/internal/acmedns"
	"eridian/internal/config"
	"eridian/internal/dnshost"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

// dnsMap is the content of $FLOW_DNS_MAP.
type dnsMap struct {
	Parent string            `json:"parent"`
	Ports  map[string]string `json:"ports"`
	Hosts  map[string]string `json:"hosts"`
}

func readMap() dnsMap {
	var m dnsMap
	if b, err := os.ReadFile(os.Getenv("FLOW_DNS_MAP")); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "run" {
		log.Fatal("usage: dnsctl run --config <file>")
	}
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "", "controller configuration")
	_ = fs.Parse(os.Args[2:])
	cfg, err := config.Load(*cfgPath, nil)
	if err != nil {
		log.Fatal(err)
	}
	dnshost.DefaultResolver = func() *dnshost.Resolver {
		return &dnshost.Resolver{
			Exchange: exchange,
			Parent: func(_ context.Context, name string) (string, []string, error) {
				m := readMap()
				if m.Parent == "" {
					return "", nil, fmt.Errorf("no parent zone of %s (flow map has none)", name)
				}
				labels := strings.Split(name, ".")
				return strings.Join(labels[1:], "."), []string{"parent:53"}, nil
			},
			LookupHost: func(_ context.Context, h string) ([]string, error) {
				if ip, ok := readMap().Hosts[strings.TrimSuffix(strings.ToLower(h), ".")]; ok {
					return []string{ip}, nil
				}
				return nil, fmt.Errorf("lookup %s: no such host (flow map)", h)
			},
			Timeout: 2 * time.Second,
		}
	}
	ep := os.Getenv("FLOW_DNS_PROVIDER_URL")
	ex := controller.Extras{}
	if ep != "" {
		ex.ACMEDNSEndpoints = acmedns.Endpoints{Cloudflare: ep + "/cf", Route53: ep + "/r53", AzureLogin: ep + "/aad", AzureARM: ep + "/arm",
			GoogleToken: ep + "/gtoken", GoogleDNS: ep + "/gdns"}
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	svcs := controller.ServicesExtra(cfg, logger.With("role", "controller"), ex)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := (&lifecycle.Group{Logger: logger, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...); err != nil {
		log.Fatal(err)
	}
}

// exchange sends msg to the loopback port addr maps to.
func exchange(ctx context.Context, network, addr string, msg []byte) ([]byte, error) {
	m := readMap()
	local, ok := m.Ports[addr]
	if addr == "parent:53" {
		local, ok = m.Parent, m.Parent != ""
	}
	if !ok {
		host, _, _ := net.SplitHostPort(addr)
		if host != "127.0.0.1" {
			return nil, fmt.Errorf("read %s %s: i/o timeout (not mapped by the flow)", network, addr)
		}
		local = addr
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, network, local)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	if network == "udp" {
		if _, err := c.Write(msg); err != nil {
			return nil, err
		}
		buf := make([]byte, 65535)
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...)); err != nil {
		return nil, err
	}
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	out := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err = io.ReadFull(c, out)
	return out, err
}
