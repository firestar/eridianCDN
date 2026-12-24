// Command flowtest runs the content-side delivery flows of the CDN end to
// end and prints one PASS/FAIL line per check with its evidence: publish
// and rollout (1), cache (2), request coalescing (3), purge (4), origin
// failure (5), large files (6), cache limits, restart and rollout traffic
// (11), compression (13), response headers and CORS (14), negative cache
// (15), path rules and the request check (16), access logs (17), and what
// the product does not do (gaps, recorded as INFO).
//
// It starts tools/routefixture (a real controller and five nodes with
// -publish -proxy), one more edge with a 16 MiB cache that it can stop,
// kill and start, and two scriptable origins (origin.go). Every request
// goes through the published edge listeners; nothing leaves 127.0.0.1.
//
//	go run ./tools/flowtest -port 7600 -out .fixture/flowtest.json
//	go run ./tools/flowtest -only 4,5 -repeat 3
//
// Ports used: port to port+15 (fixture), port+16 and port+17 (origins),
// port+18 (extra edge). It exits 1 when a check fails and 2 when the lab
// could not be set up. INFO lines are observations, never failures. The
// work directory is deleted at the end, also after a failure; -keep leaves it.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"eridian/internal/cli"
)

var (
	dir    = flag.String("dir", ".fixture/flowtest", "work directory (wiped first)")
	base   = flag.Int("port", 7600, "first port; see the command comment for the ports used")
	out    = flag.String("out", ".fixture/flowtest.json", "JSON result file")
	only   = flag.String("only", "", "comma-separated flows to run: 1,2,3,4,5,6,11,13,14,15,16,17,gaps (default all)")
	keep   = flag.Bool("keep", false, "keep the work directory")
	repeat = flag.Int("repeat", 1, "run the selected flows this many times on the same lab")
)

// nodeEnv makes the process run one node (the extra edge) from the config
// it names, so the runner can stop and kill it like a real server.
const nodeEnv = "FLOWTEST_NODE_CONFIG"

// Result is one check.
type Result struct {
	Flow     string    `json:"flow"`
	Round    int       `json:"round"`
	Name     string    `json:"name"`
	Status   string    `json:"status"` // PASS, FAIL, INFO, NOT RUN
	Evidence string    `json:"evidence"`
	At       time.Time `json:"at"`
}

type report struct {
	mu      sync.Mutex
	flow    string
	round   int
	results []Result
}

func (r *report) add(status, name, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := Result{Flow: r.flow, Round: r.round, Name: name, Status: status, Evidence: fmt.Sprintf(format, args...), At: time.Now().UTC()}
	r.results = append(r.results, res)
	fmt.Printf("%-7s [%s] %s: %s\n", res.Status, res.Flow, res.Name, res.Evidence)
}

// check records PASS or FAIL.
func (r *report) check(ok bool, name, format string, args ...any) bool {
	status := "FAIL"
	if ok {
		status = "PASS"
	}
	r.add(status, name, format, args...)
	return ok
}

// info records observed behaviour without judging it.
func (r *report) info(name, format string, args ...any) { r.add("INFO", name, format, args...) }

type flow struct {
	id  string
	run func(*lab)
}

var flows = []flow{{"1", flowPublish}, {"2", flowCache}, {"3", flowCoalesce}, {"4", flowPurge},
	{"5", flowOriginFailure}, {"6", flowLarge}, {"11", flowLimits},
	{"13", flowCompression}, {"14", flowHeaders}, {"15", flowNegative}, {"16", flowRules}, {"17", flowLogs}, {"gaps", flowGaps}}

// abort ends a flow that cannot continue; the rest of the run goes on.
type abort struct{ msg string }

func main() {
	if cfg := os.Getenv(nodeEnv); cfg != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		os.Exit((&cli.App{Stdout: os.Stdout, Stderr: os.Stderr}).Run(ctx, []string{"run", "--config", cfg}))
	}
	flag.Parse()
	log.SetFlags(log.Ltime)
	os.Exit(run())
}

func run() (code int) {
	var want []string
	if *only != "" {
		want = strings.Split(*only, ",")
		for _, w := range want {
			if !slices.ContainsFunc(flows, func(f flow) bool { return f.id == w }) {
				log.Printf("unknown flow %q", w)
				return 2
			}
		}
	}
	rep := &report{}
	l := &lab{rep: rep}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; l.close(); os.Exit(2) }()
	defer l.close()
	if err := guard(l.start); err != nil {
		log.Printf("lab setup failed: %v (-keep leaves the logs in %s)", err, *dir)
		return 2
	}
	started := time.Now()
	for round := 1; round <= *repeat; round++ {
		for _, f := range flows {
			if want != nil && !slices.Contains(want, f.id) {
				continue
			}
			rep.flow, rep.round = f.id, round
			fmt.Printf("\n== flow %s (round %d)\n", f.id, round)
			if err := guard(func() { f.run(l) }); err != nil {
				rep.add("NOT RUN", "rest of flow "+f.id, "aborted: %v", err)
				code = 1
			}
			l.p.reset()
			l.b.reset()
		}
	}
	count := map[string]int{}
	for _, r := range rep.results {
		count[r.Status]++
	}
	if count["FAIL"] > 0 {
		code = 1
	}
	fmt.Printf("\n%d PASS, %d FAIL, %d INFO, %d NOT RUN in %s\n", count["PASS"], count["FAIL"], count["INFO"], count["NOT RUN"],
		time.Since(started).Round(time.Second))
	for _, r := range rep.results {
		if r.Status == "FAIL" {
			fmt.Printf("  FAIL [%s] round %d %s\n", r.Flow, r.Round, r.Name)
		}
	}
	b, _ := json.MarshalIndent(map[string]any{"started_at": started.UTC(), "finished_at": time.Now().UTC(), "counts": count,
		"results": rep.results}, "", "  ")
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err == nil {
		err = os.WriteFile(*out, append(b, '\n'), 0o644)
		if err != nil {
			log.Printf("write %s: %v", *out, err)
			code = 2
		}
	}
	return code
}

// guard runs f and turns an abort into an error.
func guard(f func()) (err error) {
	defer func() {
		if v := recover(); v != nil {
			a, ok := v.(abort)
			if !ok {
				panic(v)
			}
			err = fmt.Errorf("%s", a.msg)
		}
	}()
	f()
	return nil
}

func must(err error) {
	if err != nil {
		panic(abort{err.Error()})
	}
}
