package cloud

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/dnsports"
	"eridian/internal/store"
)

// Nameserver firewall (card D5, contract v48 section 12). A cloud server
// Eridian created answers DNS only while its nameserver switch (node
// setting nameserver.enabled) is on, so UDP 53 and TCP 53 from anywhere
// are opened for exactly those servers and closed again when the switch
// is turned off. The engine follows the switch for every enrolled server
// of every provision (also servers created before v48: nothing is
// recreated), through the adapter's NameserverFirewall:
//
//   - AWS: managed security group eridian-nodes-dns per VPC (UDP and TCP
//     53 from 0.0.0.0/0 and ::/0, kept), added to or removed from the
//     primary network interface's groups
//     (ec2:ModifyNetworkInterfaceAttribute, optional in the guide);
//   - Azure: security rules eridian-dns-udp and eridian-dns-tcp in the
//     server's own network security group, added or deleted;
//   - GCP: rule eridian-dns-<network> (udp:53, tcp:53 from 0.0.0.0/0,
//     target tag eridian-dns, kept), the tag added to or removed from the
//     instance. No IPv6 twin: a GCP rule holds IPv4 or IPv6 ranges, not
//     both, and the adapter creates IPv4-only instances (no
//     ipv6AccessConfigs), so ::/0 would open nothing (D5 gap 4).
//
// Existing rules are never changed: other entries keep protocol tcp. Each
// call also says whether the server's public address is fixed; a
// nameserver whose address is lost when the server is stopped or replaced
// gets a warning (glue at the registrar would point to a wrong address).

// NameserverServer is one existing server.
type NameserverServer struct {
	Region     string
	InstanceID string
	Network    string // catalog network ID the server was created in
	Token      string // the provider idempotency token (Azure resource names)
	Name       string // node name
	OS         string
}

// NameserverAccess is a server's port 53 state after NameserverFirewall.
type NameserverAccess struct {
	// Entries are the rules opening UDP and TCP 53 (empty once closed).
	Entries []apiv1.CloudFirewallEntry
	// Address is the server's public address ("" when none); AddressFixed
	// reports whether it survives stop/start and replacement of the
	// server (Elastic IP, reserved static address not deleted with the
	// server), AddressLost when it is lost otherwise ("stopped",
	// "replaced", "stopped or replaced").
	Address      string
	AddressFixed bool
	AddressLost  string
	// Note says the adapter left the port to someone else (Shared VPC).
	Note string
}

// NameserverFirewall is optionally implemented by adapters that can open
// and close UDP and TCP 53 on one existing server. Calls are idempotent;
// open=false on a server that never had the rules changes nothing.
type NameserverFirewall interface {
	NameserverFirewall(ctx context.Context, cred Credential, srv NameserverServer, open bool) (NameserverAccess, error)
}

// Defaults of the sync.
const (
	DefaultNameserverPoll = 30 * time.Second
	nameserverResync      = 6 * time.Hour   // re-apply even without a change
	nameserverRetry       = 2 * time.Minute // after a failure
)

// nsState is what the engine last did for one node.
type nsState struct {
	provider apiv1.CloudProvider
	server   string // node name
	want     bool
	applied  bool
	at       time.Time
	err      string
	access   NameserverAccess
	managed  bool // the adapter implements NameserverFirewall
	// os and hostFirewall are the server's (CloudServer.HostFirewall, B9).
	os           string
	hostFirewall string
}

type nsTracker struct {
	mu    sync.Mutex
	nodes map[string]nsState
}

// nameserverPlanned reports whether servers placed in placement's groups
// get their nameserver switch on (estimates; failures read as off).
func (s *Service) nameserverPlanned(ctx context.Context, placement *apiv1.CloudPlacement) bool {
	st, err := s.store()
	if err != nil {
		return false
	}
	var groups []string
	if placement != nil {
		groups = placement.GroupIDs
	}
	on := false
	_ = st.View(ctx, func(r *store.ReadTx) error {
		on, err = dnsports.PlannedFor(r, groups)
		return err
	})
	return on
}

// nameserverLoop follows the nameserver switch of every cloud server.
func (s *Service) nameserverLoop(ctx context.Context) {
	poll := s.opts.NameserverPoll
	if poll <= 0 {
		poll = DefaultNameserverPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		if err := s.SyncNameservers(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("cloud nameserver firewall sync", "err", errorMessage(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// nsServer is one server the sync looks at.
type nsServer struct {
	p    apiv1.CloudProvision
	sv   apiv1.CloudServer
	want bool
}

// SyncNameservers runs one pass: for each enrolled cloud server, open or
// close port 53 when the switch changed, after a failure (every 2
// minutes) or every 6 hours; the first pass after a start applies every
// server once.
func (s *Service) SyncNameservers(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var servers []nsServer
	accounts := map[string]apiv1.CloudAccount{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		enabled, err := dnsports.EnabledNodes(r)
		if err != nil {
			return err
		}
		res, err := listAll(r, apiv1.ResourceCloudProvision)
		if err != nil {
			return err
		}
		for _, x := range res {
			p, err := decodeProvision(x)
			if err != nil {
				continue
			}
			for _, sv := range p.Servers {
				if sv.NodeID == "" || sv.InstanceID == "" ||
					(sv.State != apiv1.CloudServerEnrolled && sv.State != apiv1.CloudServerApproved) {
					continue
				}
				servers = append(servers, nsServer{p: p, sv: sv, want: enabled[sv.NodeID]})
				if _, ok := accounts[p.AccountID]; !ok {
					if ar, err := r.Get(apiv1.ResourceCloudAccount, p.AccountID); err == nil {
						if a, err := decodeAccount(ar); err == nil {
							accounts[p.AccountID] = a
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].sv.NodeID < servers[j].sv.NodeID })
	now := s.now()
	// A failed change is retried after 2 minutes, or 4 polls when the
	// engine polls faster (tests).
	retry := nameserverRetry
	if poll := s.opts.NameserverPoll; poll > 0 && 4*poll < retry {
		retry = 4 * poll
	}
	seen := map[string]bool{}
	for _, x := range servers {
		if ctx.Err() != nil {
			return nil
		}
		id := x.sv.NodeID
		seen[id] = true
		s.ns.mu.Lock()
		cur, known := s.ns.nodes[id]
		s.ns.mu.Unlock()
		due := !known || !cur.applied || cur.want != x.want || now.Sub(cur.at) >= nameserverResync
		if known && cur.err != "" && now.Sub(cur.at) < retry && cur.want == x.want {
			due = false
		}
		if !due {
			continue
		}
		next := nsState{provider: x.p.Provider, server: x.sv.Name, want: x.want, at: now, os: osOf(x.sv), hostFirewall: x.sv.HostFirewall}
		a, ok := accounts[x.p.AccountID]
		pr, perr := s.provider(x.p.Provider)
		nf, managed := pr.(NameserverFirewall)
		next.managed = managed
		switch {
		case perr != nil:
			next.err = errorMessage(perr)
		case !ok:
			next.err = "the server's cloud account no longer exists"
		case !managed:
			next.applied = true
		case a.Status == apiv1.CloudDisconnected:
			next.err = "cloud account " + a.Name + " is disconnected"
		default:
			cred, err := s.readCredential(a)
			if err != nil {
				next.err = errorMessage(err)
				break
			}
			cctx, cancel := s.call(ctx)
			acc, err := nf.NameserverFirewall(cctx, cred, NameserverServer{Region: x.p.Region, InstanceID: x.sv.InstanceID,
				Network: x.p.Network, Token: serverToken(x.p.ID, x.sv), Name: x.sv.Name, OS: osOf(x.sv)}, x.want)
			cancel()
			if err != nil {
				next.err = errorMessage(err)
				break
			}
			next.applied, next.access = true, acc
			if !known || cur.want != x.want || !cur.applied {
				verb := "closed"
				if x.want {
					verb = "opened"
				}
				s.log.Info("cloud nameserver firewall "+verb, "node", id, "server", x.sv.Name, "provider", x.p.Provider, "instance", x.sv.InstanceID)
			}
		}
		if next.err != "" {
			s.log.Warn("cloud nameserver firewall", "node", id, "server", x.sv.Name, "open", x.want, "err", next.err)
		}
		s.ns.mu.Lock()
		s.ns.nodes[id] = next
		s.ns.mu.Unlock()
	}
	s.ns.mu.Lock()
	for id := range s.ns.nodes {
		if !seen[id] {
			delete(s.ns.nodes, id)
		}
	}
	s.ns.mu.Unlock()
	return nil
}

func osOf(sv apiv1.CloudServer) string {
	if sv.Transport == "winrm" {
		return "windows"
	}
	return "linux"
}

// NameserverProblems lists what keeps a cloud server whose nameserver
// switch is on from being a reliable nameserver: port 53 could not be
// opened (or closed), the provider does not manage it, or the public
// address is lost when the server is stopped or replaced
// (dnsports.Options.Cloud). Servers Eridian did not create get nothing.
func (s *Service) NameserverProblems(nodeID string) []string {
	s.ns.mu.Lock()
	st, ok := s.ns.nodes[nodeID]
	s.ns.mu.Unlock()
	if !ok {
		return nil
	}
	var out []string
	switch {
	case st.err != "" && st.want:
		out = append(out, fmt.Sprintf("cloud firewall: could not open UDP and TCP 53 on %s (%s): %s", st.server, st.provider, st.err))
	case st.err != "":
		out = append(out, fmt.Sprintf("cloud firewall: could not close UDP and TCP 53 on %s (%s) after its nameserver was turned off: %s", st.server, st.provider, st.err))
	case st.want && !st.managed:
		out = append(out, fmt.Sprintf("cloud firewall: provider %s does not manage port 53; open UDP and TCP 53 to %s by hand", st.provider, st.server))
	}
	if !st.want {
		return out
	}
	if st.access.Note != "" {
		out = append(out, "cloud firewall: "+st.access.Note)
	}
	if st.os == "linux" && st.hostFirewall == "" {
		out = append(out, HostFirewallProblem(st.server))
	}
	if st.applied && st.access.Address != "" && !st.access.AddressFixed {
		lost := cmpOr(st.access.AddressLost, "stopped or replaced")
		out = append(out, fmt.Sprintf("public address %s of %s is not fixed: it changes when the server is %s, and glue records and NS answers would then point to the old address; give the server a fixed address (%s) and see docs/nameserver-servers.md before replacing it",
			st.access.Address, st.server, lost, fixedHint(st.provider)))
	}
	return out
}

// HostFirewallProblem is the warning for a Linux cloud server installed
// before 1.4.0 (B9): that install did not open UDP/TCP 53 in the
// server's own firewall, so with ufw or firewalld active the provider
// firewall is open and the server still drops DNS. The controller cannot
// fix it (the bootstrap access is revoked and the node service has no
// rights on the host firewall); the operator runs the command once.
// dnsports drops it while the controller's port check gets answers.
func HostFirewallProblem(server string) string {
	return dnsports.HostFirewallPrefix + server + " was installed before Eridian 1.4.0, which did not open port 53 in the server's own firewall; " +
		"if ufw or firewalld is active there, DNS is dropped although the provider firewall allows it. On the server run " +
		"`sudo ufw allow 53/udp && sudo ufw allow 53/tcp` (ufw) or " +
		"`sudo firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && sudo firewall-cmd --reload` (firewalld); " +
		"check first with `sudo ufw status` or `sudo firewall-cmd --state`"
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func fixedHint(p apiv1.CloudProvider) string {
	if s, ok := apiv1.CloudProviderSpecOf(p); ok && s.FixedAddressHint != "" {
		return s.FixedAddressHint
	}
	return "a reserved static address"
}

// NameserverEntries are the two plan entries opening port 53 from
// anywhere (UDP and TCP), with name, kind, scope and targets filled in by
// the adapter.
func NameserverEntries(name string, kind apiv1.CloudFirewallKind, action apiv1.CloudFirewallAction, sources []string) []apiv1.CloudFirewallEntry {
	var out []apiv1.CloudFirewallEntry
	for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
		out = append(out, apiv1.CloudFirewallEntry{Name: name, Kind: kind, Action: action, Protocol: proto,
			Ports: []int{apiv1.NameserverPort}, Sources: append([]string(nil), sources...), Purpose: apiv1.FirewallPurposeRole,
			Note: "nameserver: opened only while the server's nameserver switch is on"})
	}
	return out
}

// NameserverNote joins the adapter note of a NameserverAccess.
func NameserverNote(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}
