package v1

// Inbound firewall of a provisioning request (card CS7, contract v34).
// Adapters open the node roles' ports when they create servers (AWS
// managed security groups per VPC, an Azure network security group per
// server, GCP firewall rules per network). The estimate lists what that
// will create or reuse so operators see which ports are opened, and to
// which sources, before they pay; the provision records the reviewed plan.
// All fields are additive and omitted when empty: older clients ignore
// them, and adapters without a planner simply leave the plan out.

// CloudFirewallKind is the provider object holding a rule.
type CloudFirewallKind string

const (
	CloudFirewallSecurityGroup CloudFirewallKind = "security_group" // AWS; OpenStack security group (OVHcloud, v49)
	CloudFirewallNSG           CloudFirewallKind = "nsg"            // Azure network security group
	CloudFirewallRule          CloudFirewallKind = "firewall_rule"  // GCP VPC firewall rule
	// CloudFirewallObject (v49) is a provider firewall object attached to
	// servers (Hetzner Cloud firewall, DigitalOcean cloud firewall, Vultr
	// firewall group, Linode cloud firewall).
	CloudFirewallObject CloudFirewallKind = "cloud_firewall"
	// CloudFirewallHost (card B11) is the server's own firewall (nftables
	// rules Eridian puts in the first-boot data), used when the provider
	// firewall cannot be: an OVHcloud project whose security group quota
	// is 0 leaves only the project's default group, which allows all
	// inbound traffic. It is weaker than a provider firewall: traffic
	// reaches the server before it is filtered, a server whose firewall
	// is stopped or broken (by root on it) is open, and nothing filters
	// in the moment between the network coming up at first boot and the
	// rules loading (only key-only SSH listens then).
	CloudFirewallHost CloudFirewallKind = "host_firewall"
)

// CloudFirewallAction is what provisioning does with a rule.
type CloudFirewallAction string

const (
	// CloudFirewallCreate: the rule (or the object holding it) does not
	// exist yet and is created.
	CloudFirewallCreate CloudFirewallAction = "create"
	// CloudFirewallReuse: an existing rule already opens the port and is
	// used as it is (its current sources are listed).
	CloudFirewallReuse CloudFirewallAction = "reuse"
	// CloudFirewallUnknown: the adapter could not look (for example a
	// permission to list firewalls is missing); the rule is created
	// unless it exists.
	CloudFirewallUnknown CloudFirewallAction = "unknown"
)

// Valid reports whether a is a known action.
func (a CloudFirewallAction) Valid() bool {
	return a == CloudFirewallCreate || a == CloudFirewallReuse || a == CloudFirewallUnknown
}

// Valid reports whether k is a known kind.
func (k CloudFirewallKind) Valid() bool {
	return k == CloudFirewallSecurityGroup || k == CloudFirewallNSG || k == CloudFirewallRule || k == CloudFirewallObject || k == CloudFirewallHost
}

// AnyIPv4 and AnyIPv6 are the "whole internet" sources.
const (
	AnyIPv4 = "0.0.0.0/0"
	AnyIPv6 = "::/0"
)

// CloudFirewallEntry is one inbound rule provisioning creates or reuses.
type CloudFirewallEntry struct {
	// Name is the provider object operators find in the provider's
	// console: security group name (AWS), network security group name
	// (Azure, one per server: <server>-nsg with the server's resource
	// name), firewall rule name (GCP).
	Name string            `json:"name"`
	Kind CloudFirewallKind `json:"kind"`
	// Rule names the rule inside Name when they differ (Azure security
	// rule names).
	Rule   string              `json:"rule,omitempty"`
	Action CloudFirewallAction `json:"action"`
	// Protocol is "tcp" or (v48, nameservers) "udp". Plans recorded
	// before v48 carry "tcp" only; "" reads as tcp.
	Protocol string `json:"protocol"`
	Ports    []int  `json:"ports"`
	// Sources are the allowed source ranges: CIDRs, or "*" (Azure: any
	// address). A reused rule lists its current sources.
	Sources []string `json:"sources"`
	// Public is set when Sources include the whole internet (0.0.0.0/0,
	// ::/0 or *).
	Public bool `json:"public,omitempty"`
	// Roles whose port the rule opens.
	Roles []Role `json:"roles,omitempty"`
	// Scope is where the rule applies: "vpc vpc-0abc" (AWS), "per
	// server" (Azure), "network default" (GCP).
	Scope string `json:"scope,omitempty"`
	// Targets says which servers the rule reaches when it is not obvious
	// (GCP network tags).
	Targets []string `json:"targets,omitempty"`
	Note    string   `json:"note,omitempty"`
	// Purpose says why the rule exists (v37, card PD2): "role" (a node
	// role's port, open to everyone), "controller" (SSH/WinRM and the
	// node control listener, open only to the controller's egress
	// addresses) or "web" (80/443 for edges). "" = role.
	Purpose string `json:"purpose,omitempty"`
}

// Firewall rule purposes (CloudFirewallEntry.Purpose, v37).
const (
	FirewallPurposeRole       = "role"
	FirewallPurposeController = "controller"
	FirewallPurposeWeb        = "web"
)

// Firewall rule protocols (CloudFirewallEntry.Protocol). UDP is new in
// v48: a server whose nameserver switch (node setting
// nameserver.enabled) is on gets UDP 53 and TCP 53 from anywhere, as two
// entries of purpose role; every other rule stays TCP.
const (
	FirewallTCP = "tcp"
	FirewallUDP = "udp"
)

// NameserverPort is the port resolvers ask nameservers on (UDP and TCP).
const NameserverPort = 53

// CloudFirewallPlan is the inbound firewall of a request.
type CloudFirewallPlan struct {
	Entries []CloudFirewallEntry `json:"entries"`
	// Note explains a plan that is incomplete or empty (a Shared VPC
	// network whose firewall the host project manages, a lookup that
	// failed).
	Note string `json:"note,omitempty"`
	// Lifetime says what happens to the rules when the servers are
	// deleted: "kept" (shared, never deleted by Eridian) or
	// "deleted_with_server".
	Lifetime string `json:"lifetime,omitempty"`
	// HostOnly (card B11) is set when the provider filters nothing for
	// these servers and every entry is in the server's own firewall
	// (kind host_firewall); Warning then says plainly why that is weaker.
	HostOnly bool   `json:"host_only,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// Firewall lifetimes.
const (
	FirewallKept              = "kept"
	FirewallDeletedWithServer = "deleted_with_server"
)

// IsPublicSource reports whether a source is the whole internet.
func IsPublicSource(s string) bool {
	return s == AnyIPv4 || s == AnyIPv6 || s == "*"
}

// MarkPublic sets each entry's Public from its sources.
func (p *CloudFirewallPlan) MarkPublic() {
	if p == nil {
		return
	}
	for i := range p.Entries {
		p.Entries[i].Public = false
		for _, s := range p.Entries[i].Sources {
			if IsPublicSource(s) {
				p.Entries[i].Public = true
			}
		}
	}
}

// Validate checks plan invariants (nil is valid: no plan).
func (p *CloudFirewallPlan) Validate() error {
	if p == nil {
		return nil
	}
	if len(p.Entries) > 64 {
		return NewError(CodeInvalidArgument, "firewall: at most 64 entries").WithField("firewall.entries")
	}
	switch p.Lifetime {
	case "", FirewallKept, FirewallDeletedWithServer:
	default:
		return Errorf(CodeInvalidArgument, "firewall: unknown lifetime %q", p.Lifetime).WithField("firewall.lifetime")
	}
	for i, e := range p.Entries {
		if e.Name == "" || !e.Kind.Valid() || !e.Action.Valid() {
			return Errorf(CodeInvalidArgument, "firewall.entries[%d]: name, kind and action required", i).WithField("firewall.entries")
		}
		if e.Protocol != "" && e.Protocol != FirewallTCP && e.Protocol != FirewallUDP {
			return Errorf(CodeInvalidArgument, "firewall.entries[%d]: protocol must be tcp or udp", i).WithField("firewall.entries")
		}
		if len(e.Ports) == 0 {
			return Errorf(CodeInvalidArgument, "firewall.entries[%d]: ports required", i).WithField("firewall.entries")
		}
		for _, port := range e.Ports {
			if port < 1 || port > 65535 {
				return Errorf(CodeInvalidArgument, "firewall.entries[%d]: port %d out of range", i, port).WithField("firewall.entries")
			}
		}
	}
	return nil
}
