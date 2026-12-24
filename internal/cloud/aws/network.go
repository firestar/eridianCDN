package aws

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Subnet routing, from the subnet's route table (its explicit association,
// else the VPC's main table): the IPv4 default route decides whether the
// subnet is public (internet gateway), private with egress (NAT gateway,
// transit gateway, instance, VPN) or private without internet.
const (
	routeUnknown = ""
	routePublic  = "public"
	routeEgress  = "egress"
	routeNone    = "none"
)

type subnetInfo struct {
	ID, VPC, AZ, CIDR, Name string
	MapPublicIP             bool
	Route                   string
}

type xmlSubnet struct {
	ID          string `xml:"subnetId"`
	VPC         string `xml:"vpcId"`
	AZ          string `xml:"availabilityZone"`
	CIDR        string `xml:"cidrBlock"`
	State       string `xml:"state"`
	MapPublicIP bool   `xml:"mapPublicIpOnLaunch"`
	Tags        []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

// describeSubnets lists available subnets (all, or the given IDs) with
// their routing. A route table read that fails leaves Route unknown.
func (p *Provider) describeSubnets(ctx context.Context, k keys, region string, ids ...string) ([]subnetInfo, error) {
	var out []subnetInfo
	next := ""
	for range 50 {
		v := url.Values{"Action": {"DescribeSubnets"}, "Filter.1.Name": {"state"}, "Filter.1.Value.1": {"available"}}
		for i, id := range ids {
			v.Set(fmt.Sprintf("SubnetId.%d", i+1), id)
		}
		if next != "" {
			v.Set("NextToken", next)
		}
		if len(ids) == 0 {
			v.Set("MaxResults", "1000")
		}
		var res struct {
			Subnets []xmlSubnet `xml:"subnetSet>item"`
			Next    string      `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, err
		}
		for _, s := range res.Subnets {
			if !subnetRe.MatchString(s.ID) {
				continue
			}
			si := subnetInfo{ID: s.ID, VPC: s.VPC, AZ: s.AZ, CIDR: s.CIDR, MapPublicIP: s.MapPublicIP}
			for _, t := range s.Tags {
				if t.Key == "Name" && t.Value != "" {
					si.Name = trim(t.Value)
				}
			}
			out = append(out, si)
		}
		if next = res.Next; next == "" {
			break
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	routes, err := p.routes(ctx, k, region, out)
	if err != nil {
		p.log.Debug("aws route tables unavailable; subnets labelled by mapPublicIpOnLaunch", "region", region, "code", codeOf(err))
		return out, nil
	}
	for i := range out {
		out[i].Route = routes[out[i].ID]
	}
	return out, nil
}

// routes classifies each subnet's IPv4 default route.
func (p *Provider) routes(ctx context.Context, k keys, region string, subnets []subnetInfo) (map[string]string, error) {
	var vpcs []string
	seen := map[string]bool{}
	for _, s := range subnets {
		if !seen[s.VPC] {
			seen[s.VPC] = true
			vpcs = append(vpcs, s.VPC)
		}
	}
	sort.Strings(vpcs)
	explicit := map[string]string{} // subnet -> route class
	mainOf := map[string]string{}   // vpc -> main table route class
	next := ""
	for range 50 {
		v := url.Values{"Action": {"DescribeRouteTables"}, "Filter.1.Name": {"vpc-id"}, "MaxResults": {"100"}}
		for i, id := range vpcs {
			v.Set(fmt.Sprintf("Filter.1.Value.%d", i+1), id)
		}
		if next != "" {
			v.Set("NextToken", next)
		}
		var res struct {
			Tables []struct {
				VPC          string `xml:"vpcId"`
				Associations []struct {
					Main   bool   `xml:"main"`
					Subnet string `xml:"subnetId"`
				} `xml:"associationSet>item"`
				Routes []struct {
					Dest        string `xml:"destinationCidrBlock"`
					Gateway     string `xml:"gatewayId"`
					NAT         string `xml:"natGatewayId"`
					Transit     string `xml:"transitGatewayId"`
					Instance    string `xml:"instanceId"`
					Interface   string `xml:"networkInterfaceId"`
					CoreNetwork string `xml:"coreNetworkArn"`
					State       string `xml:"state"`
				} `xml:"routeSet>item"`
			} `xml:"routeTableSet>item"`
			Next string `xml:"nextToken"`
		}
		if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Tables {
			class := routeNone
			for _, r := range t.Routes {
				if r.Dest != "0.0.0.0/0" || r.State == "blackhole" {
					continue
				}
				switch {
				case strings.HasPrefix(r.Gateway, "igw-"):
					class = routePublic
				case r.NAT != "" || r.Transit != "" || r.Instance != "" || r.Interface != "" || r.CoreNetwork != "" || strings.HasPrefix(r.Gateway, "vgw-"):
					if class != routePublic {
						class = routeEgress
					}
				}
			}
			for _, a := range t.Associations {
				if a.Main {
					mainOf[t.VPC] = class
				}
				if a.Subnet != "" {
					explicit[a.Subnet] = class
				}
			}
		}
		if next = res.Next; next == "" {
			break
		}
	}
	out := map[string]string{}
	for _, s := range subnets {
		if c, ok := explicit[s.ID]; ok {
			out[s.ID] = c
		} else {
			out[s.ID] = mainOf[s.VPC]
		}
	}
	return out, nil
}

// public reports whether servers in s get a public address.
func (s subnetInfo) public() bool {
	if s.Route == routeUnknown {
		return s.MapPublicIP
	}
	return s.Route == routePublic
}

// option is the catalog entry of s: labelled public or private, with
// what that means for the servers.
func (s subnetInfo) option(region string) apiv1.CloudOption {
	name := s.ID
	if s.Name != "" {
		name = s.Name + " (" + s.ID + ")"
	}
	kind := "private"
	if s.public() {
		kind = "public"
	}
	auto := "off"
	if s.MapPublicIP {
		auto = "on"
	}
	o := apiv1.CloudOption{ID: s.ID, Name: fmt.Sprintf("%s · %s · %s · %s · %s", name, kind, s.VPC, s.AZ, s.CIDR), Regions: []string{region}}
	switch s.Route {
	case routePublic:
		o.Detail = "public: internet gateway route; servers get a public IPv4 address (mapPublicIpOnLaunch " + auto + ")"
	case routeEgress:
		o.Detail = "private: no public address, outbound through NAT or a gateway; only a controller inside the VPC or a connected network (VPN, peering) can reach these servers (mapPublicIpOnLaunch " + auto + ")"
	case routeNone:
		o.Reason = apiv1.NetworkNoEgress
		o.Detail = "private without NAT: no route to the internet; only a controller inside the VPC or a connected network can reach these servers (mapPublicIpOnLaunch " + auto + ")"
	default:
		o.Detail = kind + " by mapPublicIpOnLaunch " + auto + " (route tables not readable)"
	}
	return o
}

// subnets lists region's subnets for the catalog.
func (p *Provider) subnets(ctx context.Context, k keys, region string) ([]apiv1.CloudOption, error) {
	list, err := p.describeSubnets(ctx, k, region)
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.CloudOption, 0, len(list))
	for _, s := range list {
		out = append(out, s.option(region))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// subnet reads the subnet a server launches into.
func (p *Provider) subnet(ctx context.Context, k keys, region, id string) (subnetInfo, error) {
	list, err := p.describeSubnets(ctx, k, region, id)
	if codeOf(err) == "InvalidSubnetID.NotFound" || codeOf(err) == "InvalidSubnetID.Malformed" || (err == nil && len(list) != 1) {
		return subnetInfo{}, invalid("network", "aws: subnet %s is not available in %s", id, region)
	}
	if err != nil {
		return subnetInfo{}, inRegion(region, "ec2:DescribeSubnets", err)
	}
	if !vpcRe.MatchString(list[0].VPC) {
		return subnetInfo{}, invalid("network", "aws: subnet %s has no VPC", id)
	}
	return list[0], nil
}

// ---- managed security groups ----

// SecurityGroupPrefix names the managed security groups, one per role and
// VPC: eridian-nodes-agent (7401 peer transfers), eridian-nodes-lookup
// (7402 zone requests), eridian-nodes-edge (7403 content). They are
// created on first use, reused by every server in the VPC, and never
// deleted (deleting servers keeps them; Eridian never deletes or edits
// security groups it did not create).
const SecurityGroupPrefix = "eridian-nodes-"

// rolePorts are the inbound TCP ports of each role (docs: ports topic,
// operator guide "Ports").
var rolePorts = []struct {
	role apiv1.Role
	port int
	what string
}{
	{apiv1.RoleAgent, 7401, "Eridian agent peer transfers (mutual TLS)"},
	{apiv1.RoleLookup, 7402, "Eridian lookup zone requests (HTTP)"},
	{apiv1.RoleEdge, 7403, "Eridian edge content (HTTP)"},
}

type xmlPerm struct {
	Protocol string   `xml:"ipProtocol"`
	From     int      `xml:"fromPort"`
	To       int      `xml:"toPort"`
	IPv4     []string `xml:"ipRanges>item>cidrIp"`
	IPv6     []string `xml:"ipv6Ranges>item>cidrIpv6"`
	Groups   []string `xml:"groups>item>groupId"`
	Prefixes []string `xml:"prefixListIds>item>prefixListId"`
}

func (r xmlPerm) covers(port int) bool {
	return r.Protocol == "-1" || ((r.Protocol == "tcp" || r.Protocol == "6") && r.From <= port && port <= r.To)
}

type xmlGroup struct {
	ID    string    `xml:"groupId"`
	Name  string    `xml:"groupName"`
	VPC   string    `xml:"vpcId"`
	Perms []xmlPerm `xml:"ipPermissions>item"`
}

// opens reports whether g already has an inbound rule for TCP port (from
// any source: an operator who narrowed the source keeps it narrowed).
func (g xmlGroup) opens(port int) bool {
	for _, r := range g.Perms {
		if r.covers(port) {
			return true
		}
	}
	return false
}

// sources lists where g's rules for port allow traffic from: CIDRs,
// security groups and prefix lists, in that order, without repeats.
func (g xmlGroup) sources(port int) []string {
	var out []string
	for _, r := range g.Perms {
		if !r.covers(port) {
			continue
		}
		for _, list := range [][]string{r.IPv4, r.IPv6, r.Groups, r.Prefixes} {
			for _, s := range list {
				if s != "" && !slices.Contains(out, s) {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// wantGroups returns the indexes into rolePorts the roles need (agent
// when roles is empty; a lookup without the agent role also gets the
// peer group, cloud.PortRoles) and the managed group name of each.
func wantGroups(roles []apiv1.Role) ([]int, []string, error) {
	roles = cloud.PortRoles(roles)
	var want []int // indexes into rolePorts
	for i, rp := range rolePorts {
		if slices.Contains(roles, rp.role) {
			want = append(want, i)
		}
	}
	if len(want) == 0 {
		return nil, nil, invalid("roles", "aws: roles %v have no inbound ports", roles)
	}
	names := make([]string, len(want))
	for i, w := range want {
		names[i] = SecurityGroupPrefix + string(rolePorts[w].role)
	}
	return want, names, nil
}

// ensureGroups returns the managed security groups for roles in vpc,
// creating missing groups and missing port rules. Idempotent: groups are
// found by VPC and name; a concurrent create (InvalidGroup.Duplicate) or
// rule (InvalidPermission.Duplicate) is not an error.
func (p *Provider) ensureGroups(ctx context.Context, k keys, region, vpc string, roles []apiv1.Role) ([]string, error) {
	want, names, err := wantGroups(roles)
	if err != nil {
		return nil, err
	}
	found, err := p.findGroups(ctx, k, region, vpc, names)
	if err != nil {
		return nil, inRegion(region, "ec2:DescribeSecurityGroups", err)
	}
	ids := make([]string, len(want))
	for i, w := range want {
		rp := rolePorts[w]
		g, ok := found[names[i]]
		if !ok {
			if g, err = p.createGroup(ctx, k, region, vpc, names[i], rp.role, rp.what); err != nil {
				return nil, err
			}
		}
		if !g.opens(rp.port) {
			if err := p.authorize(ctx, k, region, g.ID, rp.port, rp.what); err != nil {
				return nil, err
			}
		}
		ids[i] = g.ID
	}
	return ids, nil
}

func (p *Provider) findGroups(ctx context.Context, k keys, region, vpc string, names []string) (map[string]xmlGroup, error) {
	v := url.Values{"Action": {"DescribeSecurityGroups"}, "Filter.1.Name": {"vpc-id"}, "Filter.1.Value.1": {vpc}, "Filter.2.Name": {"group-name"}}
	for i, n := range names {
		v.Set(fmt.Sprintf("Filter.2.Value.%d", i+1), n)
	}
	var res struct {
		Groups []xmlGroup `xml:"securityGroupInfo>item"`
	}
	if err := p.c.query(ctx, k, "ec2", region, v, &res); err != nil {
		return nil, err
	}
	out := map[string]xmlGroup{}
	for _, g := range res.Groups {
		if g.VPC == vpc && groupRe.MatchString(g.ID) {
			out[g.Name] = g
		}
	}
	return out, nil
}

// createGroup creates a managed group, tagged on create. A policy that
// allows ec2:CreateTags only for RunInstances refuses the tags: the
// group is then created untagged (its name identifies it).
func (p *Provider) createGroup(ctx context.Context, k keys, region, vpc, name string, role apiv1.Role, what string) (xmlGroup, error) {
	base := url.Values{"Action": {"CreateSecurityGroup"}, "GroupName": {name}, "VpcId": {vpc},
		"GroupDescription": {"Managed by Eridian: inbound " + what + "; kept when servers are deleted"}}
	tagged := url.Values{}
	for key, vals := range base {
		tagged[key] = vals
	}
	setTags(tagged, map[string]string{"Name": name, "eridian-managed": "security-group", "eridian-role": string(role)}, "security-group")
	var res struct {
		ID string `xml:"groupId"`
	}
	err := p.c.query(ctx, k, "ec2", region, tagged, &res)
	if deniedCodes[codeOf(err)] {
		res.ID = ""
		if err = p.c.query(ctx, k, "ec2", region, base, &res); err == nil {
			p.log.Info("aws security group created without tags (ec2:CreateTags not allowed for CreateSecurityGroup)", "region", region, "group", name)
		}
	}
	if codeOf(err) == "InvalidGroup.Duplicate" {
		// Created meanwhile by a concurrent launch: use that one.
		found, ferr := p.findGroups(ctx, k, region, vpc, []string{name})
		if ferr != nil {
			return xmlGroup{}, inRegion(region, "ec2:DescribeSecurityGroups", ferr)
		}
		if g, ok := found[name]; ok {
			return g, nil
		}
	}
	if err != nil {
		return xmlGroup{}, inRegion(region, "ec2:CreateSecurityGroup", err)
	}
	if !groupRe.MatchString(res.ID) {
		return xmlGroup{}, apiv1.NewError(apiv1.CodeUnavailable, "aws ec2: CreateSecurityGroup returned no group ID")
	}
	p.log.Info("aws security group created", "region", region, "vpc", vpc, "group", name, "id", res.ID)
	return xmlGroup{ID: res.ID, Name: name, VPC: vpc}, nil
}

// authorize opens TCP port from anywhere (IPv4 and IPv6) in group.
func (p *Provider) authorize(ctx context.Context, k keys, region, group string, port int, what string) error {
	v := url.Values{"Action": {"AuthorizeSecurityGroupIngress"}, "GroupId": {group},
		"IpPermissions.1.IpProtocol": {"tcp"}, "IpPermissions.1.FromPort": {fmt.Sprint(port)}, "IpPermissions.1.ToPort": {fmt.Sprint(port)},
		"IpPermissions.1.IpRanges.1.CidrIp": {"0.0.0.0/0"}, "IpPermissions.1.IpRanges.1.Description": {what},
		"IpPermissions.1.Ipv6Ranges.1.CidrIpv6": {"::/0"}, "IpPermissions.1.Ipv6Ranges.1.Description": {what}}
	err := p.c.query(ctx, k, "ec2", region, v, nil)
	if codeOf(err) == "InvalidPermission.Duplicate" {
		return nil
	}
	return inRegion(region, "ec2:AuthorizeSecurityGroupIngress", err)
}

// ---- the controller's access and web ports (card PD2) ----

// ControlGroup lets only the controller in: SSH 22 (Linux) or WinRM 5986
// (Windows) and the node control listener 7405, from the controller's
// egress addresses. Its rules follow those addresses: missing ones are
// added, rules from other sources on those ports removed. WebGroup opens
// 80/443 to everyone on edges that asked for it. Both are managed per
// VPC like the role groups and never deleted.
const (
	ControlGroup = SecurityGroupPrefix + "control"
	WebGroup     = SecurityGroupPrefix + "web"
)

var webPorts = []int{80, 443}

// allows reports whether g has a TCP rule for exactly port from cidr.
func (g xmlGroup) allows(port int, cidr string) bool {
	for _, r := range g.Perms {
		if (r.Protocol == "tcp" || r.Protocol == "6") && r.From == port && r.To == port &&
			(slices.Contains(r.IPv4, cidr) || slices.Contains(r.IPv6, cidr)) {
			return true
		}
	}
	return false
}

// stale lists g's (port, cidr) rules on ports from sources not in keep.
func (g xmlGroup) stale(ports []int, keep []string) [][2]string {
	var out [][2]string
	for _, r := range g.Perms {
		if (r.Protocol != "tcp" && r.Protocol != "6") || r.From != r.To || !slices.Contains(ports, r.From) {
			continue
		}
		for _, c := range append(slices.Clone(r.IPv4), r.IPv6...) {
			if !slices.Contains(keep, c) {
				out = append(out, [2]string{fmt.Sprint(r.From), c})
			}
		}
	}
	return out
}

// ingress adds (or with revoke removes) TCP port from cidr.
func (p *Provider) ingress(ctx context.Context, k keys, region, group string, port int, cidr, what string, revoke bool) error {
	action := "AuthorizeSecurityGroupIngress"
	if revoke {
		action = "RevokeSecurityGroupIngress"
	}
	v := url.Values{"Action": {action}, "GroupId": {group},
		"IpPermissions.1.IpProtocol": {"tcp"}, "IpPermissions.1.FromPort": {fmt.Sprint(port)}, "IpPermissions.1.ToPort": {fmt.Sprint(port)}}
	if strings.Contains(cidr, ":") {
		v.Set("IpPermissions.1.Ipv6Ranges.1.CidrIpv6", cidr)
		if !revoke {
			v.Set("IpPermissions.1.Ipv6Ranges.1.Description", what)
		}
	} else {
		v.Set("IpPermissions.1.IpRanges.1.CidrIp", cidr)
		if !revoke {
			v.Set("IpPermissions.1.IpRanges.1.Description", what)
		}
	}
	err := p.c.query(ctx, k, "ec2", region, v, nil)
	if codeOf(err) == "InvalidPermission.Duplicate" || codeOf(err) == "InvalidPermission.NotFound" {
		return nil
	}
	return inRegion(region, "ec2:"+action, err)
}

// controlPorts are every port the control group may hold.
func controlPorts(ctl cloud.ControlAccess) []int {
	return []int{cloud.SSHPort, cloud.WinRMPort, ctl.Ports("")[1]}
}

// ensureControl returns the control group of vpc with ctl.Ports(os) open
// from ctl.Sources only.
func (p *Provider) ensureControl(ctx context.Context, k keys, region, vpc, os string, ctl cloud.ControlAccess) (string, error) {
	if len(ctl.Sources) == 0 {
		return "", cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "aws: the controller's egress address is required to open SSH/WinRM to it"))
	}
	g, err := p.ensureGroup(ctx, k, region, vpc, ControlGroup, "", "Eridian controller access (SSH/WinRM and node control listener) from its egress addresses only")
	if err != nil {
		return "", err
	}
	for _, port := range ctl.Ports(os) {
		for _, src := range ctl.Sources {
			if !g.allows(port, src) {
				if err := p.ingress(ctx, k, region, g.ID, port, src, "Eridian controller", false); err != nil {
					return "", err
				}
			}
		}
	}
	for _, st := range g.stale(controlPorts(ctl), ctl.Sources) {
		port := 0
		fmt.Sscan(st[0], &port)
		if err := p.ingress(ctx, k, region, g.ID, port, st[1], "", true); err != nil {
			return "", err
		}
		p.log.Info("aws: removed a stale source from the controller access group", "region", region, "group", g.ID, "port", port, "source", st[1])
	}
	return g.ID, nil
}

// ensureWeb returns the web group of vpc with 80/443 open to everyone.
func (p *Provider) ensureWeb(ctx context.Context, k keys, region, vpc string) (string, error) {
	g, err := p.ensureGroup(ctx, k, region, vpc, WebGroup, apiv1.RoleEdge, "Eridian edge HTTP/HTTPS (ACME http-01 and serving)")
	if err != nil {
		return "", err
	}
	for _, port := range webPorts {
		if !g.opens(port) {
			if err := p.authorize(ctx, k, region, g.ID, port, "Eridian edge web"); err != nil {
				return "", err
			}
		}
	}
	return g.ID, nil
}

// ensureGroup finds or creates a managed group by name in vpc.
func (p *Provider) ensureGroup(ctx context.Context, k keys, region, vpc, name string, role apiv1.Role, what string) (xmlGroup, error) {
	found, err := p.findGroups(ctx, k, region, vpc, []string{name})
	if err != nil {
		return xmlGroup{}, inRegion(region, "ec2:DescribeSecurityGroups", err)
	}
	if g, ok := found[name]; ok {
		return g, nil
	}
	return p.createGroup(ctx, k, region, vpc, name, role, what)
}

// ---- firewall plan (card CS7) ----

var _ cloud.FirewallPlanner = (*Provider)(nil)

// FirewallPlan lists the managed security groups Create attaches for
// req: one per role in the subnet's VPC, created with TCP <port> from
// 0.0.0.0/0 and ::/0 when missing, reused (with their current sources)
// when they already open the port; the controller access group (card
// PD2) with the admin port and control listener from the controller's
// egress addresses only; the web group when asked. Describe calls only;
// nothing changes.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	switch {
	case !regionRe.MatchString(req.Region):
		return apiv1.CloudFirewallPlan{}, invalid("region", "aws: %q is not a region", req.Region)
	case !subnetRe.MatchString(req.Network):
		return apiv1.CloudFirewallPlan{}, invalid("network", "aws: %q is not a subnet ID", req.Network)
	}
	want, names, err := wantGroups(req.Roles)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept}
	for i, w := range want {
		rp := rolePorts[w]
		plan.Entries = append(plan.Entries, apiv1.CloudFirewallEntry{Name: names[i], Kind: apiv1.CloudFirewallSecurityGroup,
			Action: apiv1.CloudFirewallUnknown, Protocol: "tcp", Ports: []int{rp.port},
			Sources: []string{apiv1.AnyIPv4, apiv1.AnyIPv6}, Roles: cloud.EntryRoles(req.Roles, rp.role), Purpose: apiv1.FirewallPurposeRole})
	}
	plan.Entries = append(plan.Entries, apiv1.CloudFirewallEntry{Name: ControlGroup, Kind: apiv1.CloudFirewallSecurityGroup,
		Action: apiv1.CloudFirewallUnknown, Protocol: "tcp", Ports: req.Control.Ports(req.OS),
		Sources: slices.Clone(req.Control.Sources), Purpose: apiv1.FirewallPurposeController})
	if req.Web && slices.Contains(req.Roles, apiv1.RoleEdge) {
		plan.Entries = append(plan.Entries, apiv1.CloudFirewallEntry{Name: WebGroup, Kind: apiv1.CloudFirewallSecurityGroup,
			Action: apiv1.CloudFirewallUnknown, Protocol: "tcp", Ports: webPorts,
			Sources: []string{apiv1.AnyIPv4, apiv1.AnyIPv6}, Roles: []apiv1.Role{apiv1.RoleEdge}, Purpose: apiv1.FirewallPurposeWeb})
	}
	unknown := func(why string, err error) (apiv1.CloudFirewallPlan, error) {
		plan.Note = why + " (" + cloud.ErrorMessage(err) + "); groups missing in the VPC are created when the servers are"
		if req.Nameserver {
			plan.Entries = append(plan.Entries, nameserverPlan("", nil)...)
		}
		return plan, nil
	}
	sub, err := p.subnet(ctx, k, req.Region, req.Network)
	if err != nil {
		return unknown("could not look up the subnet's VPC", err)
	}
	all := make([]string, 0, len(plan.Entries))
	for i := range plan.Entries {
		plan.Entries[i].Scope = "vpc " + sub.VPC
		all = append(all, plan.Entries[i].Name)
	}
	if req.Nameserver {
		all = append(all, DNSGroup)
	}
	found, err := p.findGroups(ctx, k, req.Region, sub.VPC, all)
	if err != nil {
		return unknown("could not list security groups", inRegion(req.Region, "ec2:DescribeSecurityGroups", err))
	}
	for i, w := range want {
		e := &plan.Entries[i]
		g, ok := found[names[i]]
		switch {
		case !ok:
			e.Action = apiv1.CloudFirewallCreate
		case g.opens(rolePorts[w].port):
			e.Action = apiv1.CloudFirewallReuse
			e.Sources = g.sources(rolePorts[w].port)
			e.Note = "existing group " + g.ID + " is used as it is"
		default:
			// The group exists without the port: the rule is added.
			e.Action = apiv1.CloudFirewallCreate
			e.Note = "adds the rule to existing group " + g.ID
		}
	}
	for i := len(want); i < len(plan.Entries); i++ {
		e := &plan.Entries[i]
		g, ok := found[e.Name]
		if !ok {
			e.Action = apiv1.CloudFirewallCreate
			continue
		}
		complete := true
		for _, port := range e.Ports {
			if e.Purpose == apiv1.FirewallPurposeWeb {
				complete = complete && g.opens(port)
				continue
			}
			for _, src := range e.Sources {
				complete = complete && g.allows(port, src)
			}
		}
		switch {
		case complete && (e.Purpose == apiv1.FirewallPurposeWeb || len(g.stale(controlPorts(req.Control), e.Sources)) == 0):
			e.Action, e.Note = apiv1.CloudFirewallReuse, "existing group "+g.ID+" is used as it is"
		case e.Purpose == apiv1.FirewallPurposeController:
			e.Action, e.Note = apiv1.CloudFirewallCreate, "updates existing group "+g.ID+" to the controller's egress addresses (other sources are removed)"
		default:
			e.Action, e.Note = apiv1.CloudFirewallCreate, "adds the rules to existing group "+g.ID
		}
	}
	if req.Nameserver {
		plan.Entries = append(plan.Entries, nameserverPlan(sub.VPC, found)...)
	}
	plan.MarkPublic()
	return plan, nil
}
