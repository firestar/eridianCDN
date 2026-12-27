package dnsports

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Port checks from the controller (contract v48 section 12). For every
// server whose nameserver switch is on, the checker sends an SOA query
// without recursion over UDP and over TCP to the server's LAN and public
// addresses (reach role dns, else the hosts of its other roles at the
// nameserver port), for one domain assigned to it ("." when none). Any
// answer, REFUSED included, proves the port is reachable. Results feed
// DNSNameserver.problems through Problems, which card D2 calls as
// dnshost.Options.PortProblems. The controller is private: the check shows
// what its own network reaches; the delegation check is the outside view.

// Defaults of Options.
const (
	DefaultInterval    = 5 * time.Minute
	DefaultPassTimeout = 30 * time.Second
	defaultParallel    = 16
)

// Address is one address a nameserver should answer at.
type Address struct {
	Kind string // "lan" or "public"
	Addr string // host:port
}

// Target is one nameserver to check.
type Target struct {
	NodeID    string
	Platform  string
	Domain    string // a domain assigned to it ("" = ".")
	Port      int
	Addresses []Address
	// HostFirewall is the server's own firewall from its cloud install
	// (HostFirewalls; apiv1.HostFirewallEridian changes the advice).
	HostFirewall string
}

// Result is the outcome of checking one address.
type Result struct {
	Address
	UDP, TCP       bool   // an answer came back
	UDPErr, TCPErr string // why not
	RCode          int    // of the UDP answer, else the TCP answer
}

// Options configure a Checker. Every hook is optional.
type Options struct {
	Logger *slog.Logger
	// Targets lists what to check (nil: TargetsFromStore).
	Targets func(ctx context.Context) ([]Target, error)
	// LastError returns a server's last nameserver report error (nil: read
	// table dns_node_reports).
	LastError func(nodeID string) string
	// Cloud returns problems of the server's cloud firewall and address
	// (cloud.Service.NameserverProblems; nil: none).
	Cloud func(nodeID string) []string
	// Interval between full passes (default 5 minutes); Problems starts a
	// pass in the background when the last one is older.
	Interval time.Duration
	// QueryTimeout bounds one query (default 3 s), PassTimeout one pass
	// (default 30 s).
	QueryTimeout time.Duration
	PassTimeout  time.Duration
	Now          func() time.Time
}

// Checker runs and remembers port checks.
type Checker struct {
	src  auth.StoreSource
	opts Options

	mu      sync.Mutex
	results map[string][]Result // by node ID
	targets map[string]Target
	checked time.Time
	running bool
}

// New returns a Checker reading src (may be nil when Options.Targets and
// Options.LastError are set).
func New(src auth.StoreSource, opts Options) *Checker {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.QueryTimeout <= 0 {
		opts.QueryTimeout = DefaultQueryTimeout
	}
	if opts.PassTimeout <= 0 {
		opts.PassTimeout = DefaultPassTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Checker{src: src, opts: opts, results: map[string][]Result{}, targets: map[string]Target{}}
}

// Name implements lifecycle.Service.
func (c *Checker) Name() string { return "controller.dnsports" }

// Run checks every Interval until ctx ends (optional: Problems also
// starts passes on demand).
func (c *Checker) Run(ctx context.Context) error {
	if c.src != nil {
		select {
		case <-c.src.Ready():
		case <-ctx.Done():
			return nil
		}
	}
	t := time.NewTicker(c.opts.Interval)
	defer t.Stop()
	for {
		if err := c.Check(ctx); err != nil && ctx.Err() == nil {
			c.opts.Logger.Warn("nameserver port check", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Check runs one pass now and stores its results.
func (c *Checker) Check(ctx context.Context) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return nil
	}
	c.running = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, c.opts.PassTimeout)
	defer cancel()
	list := c.opts.Targets
	if list == nil {
		list = c.TargetsFromStore
	}
	targets, err := list(ctx)
	if err != nil {
		return err
	}
	results := make(map[string][]Result, len(targets))
	var mu sync.Mutex
	sem := make(chan struct{}, defaultParallel)
	var wg sync.WaitGroup
	for _, t := range targets {
		for _, a := range t.Addresses {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				r := c.probe(ctx, t, a)
				mu.Lock()
				results[t.NodeID] = append(results[t.NodeID], r)
				mu.Unlock()
			}()
		}
	}
	wg.Wait()
	byID := make(map[string]Target, len(targets))
	for _, t := range targets {
		byID[t.NodeID] = t
		sort.Slice(results[t.NodeID], func(i, j int) bool {
			a, b := results[t.NodeID][i], results[t.NodeID][j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			return a.Addr < b.Addr
		})
	}
	c.mu.Lock()
	c.results, c.targets, c.checked = results, byID, c.opts.Now()
	c.mu.Unlock()
	return nil
}

func (c *Checker) probe(ctx context.Context, t Target, a Address) Result {
	r := Result{Address: a, RCode: -1}
	name := t.Domain
	if name == "" {
		name = "."
	}
	if ans, err := Query(ctx, "udp", a.Addr, name, c.opts.QueryTimeout); err == nil {
		r.UDP, r.RCode = true, ans.RCode
	} else {
		r.UDPErr = shortErr(err)
	}
	if ans, err := Query(ctx, "tcp", a.Addr, name, c.opts.QueryTimeout); err == nil {
		r.TCP = true
		if r.RCode < 0 {
			r.RCode = ans.RCode
		}
	} else {
		r.TCPErr = shortErr(err)
	}
	return r
}

func shortErr(err error) string {
	if e, ok := err.(net.Error); ok && e.Timeout() {
		return "no answer within the timeout"
	}
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		s = s[i+2:]
	}
	return s
}

// Results returns the last results for a server and when they were taken.
func (c *Checker) Results(nodeID string) ([]Result, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.results[nodeID]), c.checked
}

// Problems lists why the server may not be reachable as a nameserver: a
// listener conflict from its last report, port check failures and cloud
// firewall or address problems. It never blocks on the network: it
// answers from the last pass and starts a new pass in the background when
// that one is older than Interval.
func (c *Checker) Problems(nodeID string) []string {
	var out []string
	if p := ProblemFromLastError(c.lastError(nodeID)); p != "" {
		out = append(out, p)
	}
	c.mu.Lock()
	stale := !c.running && c.opts.Now().Sub(c.checked) >= c.opts.Interval
	results, t, checked := slices.Clone(c.results[nodeID]), c.targets[nodeID], !c.checked.IsZero()
	c.mu.Unlock()
	if stale {
		go func() { _ = c.Check(context.Background()) }()
	}
	if checked {
		out = append(out, describe(t, results)...)
	}
	if c.opts.Cloud != nil {
		answered := checked && answersEverywhere(t, results)
		for _, p := range c.opts.Cloud(nodeID) {
			if answered && strings.HasPrefix(p, HostFirewallPrefix) {
				continue // the port check proves the host firewall lets 53 through
			}
			out = append(out, p)
		}
	}
	return out
}

// HostFirewallPrefix starts the cloud problem about a server's own
// firewall possibly dropping port 53 (B9, cloud.HostFirewallProblem).
// Problems leaves it out while the port check gets UDP and TCP answers
// at every address, so it clears once the operator opened the port.
const HostFirewallPrefix = "host firewall: "

// answersEverywhere reports whether every address of t answered over UDP
// and TCP in the last pass.
func answersEverywhere(t Target, results []Result) bool {
	if t.NodeID == "" || len(t.Addresses) == 0 || len(results) < len(t.Addresses) {
		return false
	}
	for _, r := range results {
		if !r.UDP || !r.TCP {
			return false
		}
	}
	return true
}

// describe turns one server's results into problems.
func describe(t Target, results []Result) []string {
	if t.NodeID == "" {
		return nil
	}
	port := t.Port
	if port == 0 {
		port = apiv1.NameserverPort
	}
	if len(t.Addresses) == 0 {
		return []string{fmt.Sprintf("no address to check port %d at: set the server's reach address for role dns (its public IP and port %d)", port, port)}
	}
	var out []string
	failed := false
	for _, r := range results {
		var what string
		switch {
		case !r.UDP && !r.TCP:
			what = fmt.Sprintf("does not answer over UDP or TCP (%s)", r.UDPErr)
		case !r.UDP:
			what = fmt.Sprintf("does not answer over UDP (%s); resolvers ask over UDP first", r.UDPErr)
		case !r.TCP:
			what = fmt.Sprintf("does not answer over TCP (%s); large answers and checks need TCP", r.TCPErr)
		default:
			continue
		}
		failed = true
		out = append(out, fmt.Sprintf("port %d at %s (%s address) %s, as seen from the controller's network", port, r.Addr, r.Kind, what))
	}
	if failed {
		if t.HostFirewall == apiv1.HostFirewallEridian {
			out = append(out, "to open the port: "+strings.Join(HostFirewallSteps(port), " "))
		} else {
			steps := ManualSteps(t.Platform, port)
			out = append(out, "to open the port: "+strings.Join(steps[:min(3, len(steps))], " "))
		}
	}
	return out
}

func (c *Checker) lastError(nodeID string) string {
	if c.opts.LastError != nil {
		return c.opts.LastError(nodeID)
	}
	if c.src == nil {
		return ""
	}
	st := c.src.Store()
	if st == nil {
		return ""
	}
	var raw string
	_ = st.View(context.Background(), func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT report FROM dns_node_reports WHERE node_id = ?`, nodeID).Scan(&raw)
	})
	var rep apiv1.NameserverReport
	if raw == "" || json.Unmarshal([]byte(raw), &rep) != nil {
		return ""
	}
	return rep.LastError
}

// TargetsFromStore lists every server whose nameserver switch is on with
// its addresses and one assigned domain.
func (c *Checker) TargetsFromStore(ctx context.Context) ([]Target, error) {
	if c.src == nil || c.src.Store() == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	var out []Target
	err := c.src.Store().View(ctx, func(r *store.ReadTx) error {
		var err error
		out, err = Targets(r)
		return err
	})
	return out, err
}

// Targets reads the check targets from the store.
func Targets(r *store.ReadTx) ([]Target, error) {
	servers, err := Servers(r)
	if err != nil {
		return nil, err
	}
	reach := map[string]apiv1.NodeReach{}
	if err := each(r, apiv1.ResourceNodeReach, func(res store.Resource) {
		var n apiv1.NodeReach
		if json.Unmarshal(res.Data, &n) == nil {
			reach[res.ID] = n
		}
	}); err != nil {
		return nil, err
	}
	domains := map[string]string{} // node ID -> first domain by name
	if err := each(r, apiv1.ResourceDNSDomain, func(res store.Resource) {
		var d apiv1.DNSDomain
		if json.Unmarshal(res.Data, &d) != nil || d.Backend != apiv1.DNSBackendEridian {
			return
		}
		for _, id := range d.NameserverNodeIDs {
			if cur, ok := domains[id]; !ok || d.Name < cur {
				domains[id] = d.Name
			}
		}
	}); err != nil {
		return nil, err
	}
	firewalls, err := HostFirewalls(r)
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, s := range servers {
		if !s.Enabled {
			continue
		}
		res := apiv1.ResolveReach(reach, s.NodeID, s.GroupIDs)
		out = append(out, Target{NodeID: s.NodeID, Platform: s.Platform, Domain: domains[s.NodeID], Port: s.Port(),
			Addresses: Addresses(res, s), HostFirewall: firewalls[s.NodeID]})
	}
	return out, nil
}

// Addresses are where a nameserver should answer (contract 7.6): the LAN
// and public address of reach role dns; without one, the hosts of the
// server's other reach roles (edge_http, lookup_http, then any) at the
// nameserver port; a LAN address is also taken from nameserver.listen
// when it names one IP.
func Addresses(res apiv1.ReachResolution, s Server) []Address {
	port := strconv.Itoa(s.Port())
	var lan, public string
	for _, a := range res.Addresses {
		if a.Role == apiv1.ReachRoleDNS {
			lan, public = a.LAN, a.Public
		}
	}
	host := func(pick func(apiv1.ReachAddress) string) string {
		order := []apiv1.ReachRole{apiv1.ReachRoleEdgeHTTP, apiv1.ReachRoleLookupHTTP}
		for _, role := range order {
			for _, a := range res.Addresses {
				if a.Role == role && pick(a) != "" {
					if h, _, err := net.SplitHostPort(pick(a)); err == nil {
						return h
					}
				}
			}
		}
		for _, a := range res.Addresses {
			if pick(a) != "" {
				if h, _, err := net.SplitHostPort(pick(a)); err == nil {
					return h
				}
			}
		}
		return ""
	}
	if public == "" {
		if h := host(func(a apiv1.ReachAddress) string { return a.Public }); h != "" {
			public = net.JoinHostPort(h, port)
		}
	}
	if lan == "" {
		if h := host(func(a apiv1.ReachAddress) string { return a.LAN }); h != "" {
			lan = net.JoinHostPort(h, port)
		} else if ip, err := netip.ParseAddr(s.Host()); err == nil && !ip.IsUnspecified() {
			lan = net.JoinHostPort(ip.String(), port)
		}
	}
	var out []Address
	if lan != "" {
		out = append(out, Address{Kind: "lan", Addr: lan})
	}
	if public != "" && public != lan {
		out = append(out, Address{Kind: "public", Addr: public})
	}
	return out
}
