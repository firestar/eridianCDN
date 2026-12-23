//go:build linux

// Command flowtestnet tests the network-side flows of the CDN end to end:
// HTTPS (7), routing (8), controller outage (9) and tenants (10). It
// builds the eridian binary, runs a real controller, four edges (two SFO,
// LAX, FRA) and two lookups as separate processes on 127.0.0.1, kills and
// restarts them, and sends real client requests over HTTP/1.1, HTTP/2 and
// HTTP/3. ACME, the origin and the geolocation database are local test
// servers; nothing leaves 127.0.0.1.
//
//	go run ./tools/flowtestnet -dir .fixture/flowtestnet
//	go run ./tools/flowtestnet -only 8,9
//	go run ./tools/flowtestnet -serve      # set up, then wait (browser tests)
//
// Each check prints one PASS or FAIL line with evidence. Results go to
// <dir>.json. The exit code is 1 when a check fails, 2 when setup breaks.
// A full run takes minutes: policy lifetimes are at least 60 s.
// The gap checks (G) pass while a known missing feature is missing.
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
	"strings"
	"sync"
	"syscall"
	"time"
)

type result struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"` // PASS, FAIL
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

func main() {
	dir := flag.String("dir", ".fixture/flowtestnet", "work directory (wiped first)")
	port := flag.Int("port", 7700, "first port; 100 consecutive ports are used")
	only := flag.String("only", "7,8,9,10,gaps", "flows to run")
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
		c := setup(abs, bin, *port)
		c.ready()
		if *serve {
			fmt.Printf("READY %s %s %s\n", c.api, ownerEmail, password)
			for _, n := range c.nodes {
				fmt.Printf("  %-14s http %s https %s %s\n", n.name, n.http, n.https, n.id)
			}
			<-sig
			return 0
		}
		for _, f := range strings.Split(*only, ",") {
			switch f {
			case "7":
				c.flowHTTPS()
			case "8":
				c.flowRouting()
			case "9":
				c.flowOutage()
			case "10":
				c.flowTenants()
			case "gaps":
				c.flowGaps()
			default:
				must(fmt.Errorf("unknown flow %q", f))
			}
		}
		return 0
	}()
	failed := 0
	for _, r := range results {
		if r.Status != "PASS" {
			failed++
		}
	}
	b, _ := json.MarshalIndent(map[string]any{"started": began.UTC(), "seconds": time.Since(began).Seconds(), "completed": code == 0,
		"passed": len(results) - failed, "failed": failed, "checks": results}, "", "  ")
	os.WriteFile(abs+".json", append(b, '\n'), 0o644)
	fmt.Printf("%d passed, %d failed, %.0f s, results %s.json\n", len(results)-failed, failed, time.Since(began).Seconds(), abs)
	if code == 0 && failed > 0 {
		code = 1
	}
	os.Exit(code)
}
