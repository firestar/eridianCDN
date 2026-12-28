//go:build linux

// Command flowtestnet tests the network-side flows of the CDN end to end:
// HTTPS (7), routing (8), controller outage (9), tenants (10) and
// protection (18). It builds the eridian binary, runs a real controller, four edges (two SFO,
// LAX, FRA) and two lookups as separate processes on 127.0.0.1, kills and
// restarts them, and sends real client requests over HTTP/1.1, HTTP/2 and
// HTTP/3. ACME, the origin and the geolocation database are local test
// servers; nothing leaves 127.0.0.1.
//
//	go run ./tools/flowtestnet -dir .fixture/flowtestnet
//	go run ./tools/flowtestnet -only 8,9
//	go run ./tools/flowtestnet -only 18 -old-edge /path/to/eridian-1.1.14
//	go run ./tools/flowtestnet -port 7760 -avoid 7781,7782   # a small port range
//	go run ./tools/flowtestnet -serve      # set up, then wait (browser tests)
//
// Each check prints one PASS or FAIL line with evidence. Results go to
// <dir>.json. The exit code is 1 when a check fails, 2 when setup breaks.
// A full run takes minutes: policy lifetimes are at least 60 s. The work
// directory is deleted at the end, also after a failure; -keep leaves it.
//
// Flow 18 has parts that can run alone: 18s signed links, 18i IP and
// country rules and rate limits, 18g guarded paths, 18c customer scope, 18x
// all features on one service, 18o servers of the previous release, 18u the
// upgrade of a cluster of that release (its own cluster, after the others).
// 18o and 18u need -old-edge, the eridian binary of the release before
// contract v47 (1.1.14); without it they are reported as SKIP. After any of
// them every file of the cluster is searched for signatures and keys.
//
// Flow 19 is hosted DNS (contract v48, card D8), parts 19h hosting and
// editing (API and MCP, UDP and TCP), 19o controller outage, 19d one
// nameserver down, 19c zone and wildcard certificate on a hosted domain,
// 19m moving from a mock DNS provider and back, 19p a controller-dialed
// nameserver and a 1.2.1 server, 19a automatic nameserver names (contract
// v50), hosted and at the provider, 19s open resolver, amplification and
// secrets, 19l a query flood, 19u the upgrade of a 1.2.1 cluster with
// Cloudflare-managed zones (its own cluster). Its controller is
// tools/flowtestnet/dnsctl (the real controller services with the DNS
// provider mock and a fake parent zone, so nothing leaves 127.0.0.1);
// 19p and 19u need -old-node, the 1.2.1 binary:
//
//	go run ./tools/flowtestnet -only 19 -old-node /path/to/eridian-1.2.1
//
// console.py in this directory walks the console (flow 12) in Chrome.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type result struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"` // PASS, FAIL, SKIP
	Evidence string  `json:"evidence"`
	At       float64 `json:"at_seconds"`
}

var (
	cur     *cluster
	results []result
	began   = time.Now()
	stopMu  sync.Once
)

// check records one result.
func check(id, name string, ok bool, format string, args ...any) bool {
	r := result{ID: id, Name: name, Status: "PASS", Evidence: fmt.Sprintf(format, args...), At: time.Since(began).Seconds()}
	if !ok {
		r.Status = "FAIL"
	}
	results = append(results, r)
	fmt.Printf("%s %-5s %s | %s\n", r.Status, r.ID, r.Name, r.Evidence)
	return ok
}

// skip records a part that could not run. It is not a pass.
func skip(id, name, why string) {
	results = append(results, result{ID: id, Name: name, Status: "SKIP", Evidence: why, At: time.Since(began).Seconds()})
	fmt.Printf("SKIP %-5s %s | %s\n", id, name, why)
}

// portRange lists 60 ports from first on, without those in avoid.
func portRange(first int, avoid string) (out []int) {
	not := map[string]bool{}
	for _, p := range strings.Split(avoid, ",") {
		not[strings.TrimSpace(p)] = true
	}
	for p := first; len(out) < 60; p++ {
		if !not[strconv.Itoa(p)] {
			out = append(out, p)
		}
	}
	return out
}

func main() {
	dir := flag.String("dir", ".fixture/flowtestnet", "work directory (wiped first)")
	port := flag.Int("port", 7700, "first port; up to 55 ports from there on are used")
	avoid := flag.String("avoid", "", "comma-separated ports to leave out")
	oldEdge := flag.String("old-edge", "", "eridian binary of the previous release (1.1.14), for 18o and 18u")
	oldNode := flag.String("old-node", "", "eridian binary of release 1.2.1, for 19p and 19u")
	keep := flag.Bool("keep", false, "keep the work directory")
	only := flag.String("only", "7,8,9,10,18,gaps", "flows to run; 18 is 18s,18i,18g,18c,18x,18o,18u")
	serve := flag.Bool("serve", false, "set up the cluster, print addresses and wait for a signal")
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatal(err)
	}
	stop := func() {
		stopMu.Do(func() {
			if cur != nil {
				cur.stopAll()
			}
			if !*keep {
				os.RemoveAll(abs)
				os.RemoveAll(abs + "-upgrade")
				os.RemoveAll(abs + "-dnsup")
				os.Remove(abs + "-eridian")
				os.Remove(abs + "-dnsctl")
			}
		})
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	if !*serve {
		go func() { <-sig; stop(); os.Exit(2) }()
	}
	code := func() (code int) {
		defer stop()
		defer func() {
			if p := recover(); p != nil {
				f, ok := p.(fatal)
				if !ok {
					stop()
					panic(p)
				}
				fmt.Printf("ABORT %s\n", f.msg)
				code = 2
			}
		}()
		bin := abs + "-eridian"
		must(os.MkdirAll(filepath.Dir(bin), 0o700))
		if out, err := exec.Command("go", "build", "-o", bin, "./cmd/eridian").CombinedOutput(); err != nil {
			must(fmt.Errorf("build eridian: %v %s", err, out))
		}
		flows := strings.Split(strings.Replace(strings.Replace(","+*only+",", ",18,", ",18s,18i,18g,18c,18x,18o,18u,", 1),
			",19,", ",19h,19o,19d,19c,19m,19p,19a,19s,19l,19u,", 1), ",")
		flows = slices.DeleteFunc(flows, func(f string) bool { return f == "" })
		if slices.ContainsFunc(flows, func(f string) bool { return strings.HasPrefix(f, "19") && f != "19u" }) {
			ctl := abs + "-dnsctl"
			if out, err := exec.Command("go", "build", "-o", ctl, "./tools/flowtestnet/dnsctl").CombinedOutput(); err != nil {
				must(fmt.Errorf("build dnsctl: %v %s", err, out))
			}
			beforeController = func(c *cluster) { c.startDNSLab(ctl) }
		}
		if *serve || slices.ContainsFunc(flows, func(f string) bool { return f != "18u" && f != "19u" }) {
			c := setup(abs, bin, portRange(*port, *avoid))
			c.ready()
			if *serve {
				fmt.Printf("READY %s %s %s\n", c.api, ownerEmail, password)
				for _, n := range c.nodes {
					fmt.Printf("  %-14s http %s https %s %s\n", n.name, n.http, n.https, n.id)
				}
				<-sig
				return 0
			}
			c.run(flows, *oldEdge, *oldNode)
			c.stopAll()
		}
		beforeController = nil
		if slices.Contains(flows, "19u") {
			if *oldNode == "" {
				skip("19.7x", "upgrade of a 1.2.1 cluster with Cloudflare-managed zones", "needs -old-node")
			} else {
				if !*keep {
					os.RemoveAll(abs)
				}
				part("19u", func() {
					beforeController = func(c *cluster) { c.startProviderProxy() }
					c := setup(abs+"-dnsup", *oldNode, portRange(*port, *avoid))
					defer c.stopAll()
					c.flowDNSUpgrade(bin)
				})
			}
		}
		if slices.Contains(flows, "18u") {
			if *oldEdge == "" {
				skip("18.8x", "upgrade of a cluster of the previous release", "needs -old-edge")
				return 0
			}
			if !*keep {
				os.RemoveAll(abs) // room for the second cluster
			}
			part("18u", func() {
				c := setup(abs+"-upgrade", *oldEdge, portRange(*port, *avoid))
				c.flowUpgrade(bin)
			})
		}
		return 0
	}()
	failed := 0
	skipped := 0
	for _, r := range results {
		switch r.Status {
		case "FAIL":
			failed++
		case "SKIP":
			skipped++
		}
	}
	b, _ := json.MarshalIndent(map[string]any{"started": began.UTC(), "seconds": time.Since(began).Seconds(), "completed": code == 0,
		"passed": len(results) - failed - skipped, "failed": failed, "skipped": skipped, "checks": results}, "", "  ")
	os.WriteFile(abs+".json", append(b, '\n'), 0o644)
	fmt.Printf("%d passed, %d failed, %d skipped, %.0f s, results %s.json\n", len(results)-failed-skipped, failed, skipped, time.Since(began).Seconds(), abs)
	if code == 0 && failed > 0 {
		code = 1
	}
	os.Exit(code)
}

// part runs one part of flow 18. A timeout in it is a FAIL and ends only
// that part.
func part(id string, f func()) {
	defer func() {
		if p := recover(); p != nil {
			x, ok := p.(fatal)
			if !ok {
				panic(p)
			}
			check(id, "the rest of "+id, false, "aborted: %s", x.msg)
		}
	}()
	// run runs the flows that share the cluster.
	f()
}

// run runs the flows that share the cluster.
func (c *cluster) run(flows []string, oldEdge, oldNode string) {
	protected := false
	for _, f := range flows {
		if strings.HasPrefix(f, "18") && f != "18u" {
			protected = true
		}
		switch f {
		case "7":
			c.flowHTTPS()
		case "8":
			c.flowRouting()
		case "9":
			c.flowOutage()
		case "10":
			c.flowTenants()
		case "18s":
			part(f, c.flowSigned)
		case "18i":
			part(f, c.flowAccess)
		case "18g":
			part(f, c.flowGuards)
		case "18c":
			part(f, c.flowCustomers)
		case "18x":
			part(f, c.flowCombined)
		case "18o":
			if oldEdge == "" {
				skip("18.7x", "servers of the previous release", "needs -old-edge")
			} else {
				part(f, func() { c.flowOldServers(oldEdge) })
			}
		case "18u", "19u":
		case "19h", "19o", "19d", "19c", "19m", "19p", "19a", "19s", "19l":
			part(f, func() { c.flowDNS(f, oldNode) })
		case "gaps":
			c.flowGaps()
		default:
			must(fmt.Errorf("unknown flow %q", f))
		}
	}
	if protected {
		part("18", c.flowSecrets)
	}
}
