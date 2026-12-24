package aws

import (
	"context"
	"fmt"
	"net/url"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Nameserver firewall (card D5). Servers whose nameserver switch is on get
// the managed security group eridian-nodes-dns of their VPC (UDP 53 and
// TCP 53 from 0.0.0.0/0 and ::/0, created on first use, kept like the
// role groups) added to their primary network interface; turning the
// switch off removes the group from the interface again. The instance is
// never recreated and its other groups are kept as they are.
//
// It needs one permission beyond RequiredPermissions:
// ec2:ModifyNetworkInterfaceAttribute (NameserverPermissions). Without it
// the call fails with permission_denied naming the action, and the
// console shows it as a problem of the nameserver.

// DNSGroup is the managed security group opening port 53.
const DNSGroup = SecurityGroupPrefix + "dns"

// NameserverPermissions are the IAM actions the nameserver firewall needs
// in addition to RequiredPermissions.
func NameserverPermissions() []string {
	return []string{"ec2:ModifyNetworkInterfaceAttribute"}
}

var _ cloud.NameserverFirewall = (*Provider)(nil)

// protoMatches reports whether an IpProtocol value means proto.
func protoMatches(have, proto string) bool {
	switch have {
	case "-1":
		return true
	case "tcp", "6":
		return proto == apiv1.FirewallTCP
	case "udp", "17":
		return proto == apiv1.FirewallUDP
	}
	return false
}

// opensProto reports whether g has an inbound rule for proto port.
func (g xmlGroup) opensProto(proto string, port int) bool {
	for _, r := range g.Perms {
		if protoMatches(r.Protocol, proto) && (r.Protocol == "-1" || (r.From <= port && port <= r.To)) {
			return true
		}
	}
	return false
}

// authorizeProto opens proto port from anywhere (IPv4 and IPv6) in group.
func (p *Provider) authorizeProto(ctx context.Context, k keys, region, group, proto string, port int, what string) error {
	v := url.Values{"Action": {"AuthorizeSecurityGroupIngress"}, "GroupId": {group},
		"IpPermissions.1.IpProtocol": {proto}, "IpPermissions.1.FromPort": {fmt.Sprint(port)}, "IpPermissions.1.ToPort": {fmt.Sprint(port)},
		"IpPermissions.1.IpRanges.1.CidrIp": {"0.0.0.0/0"}, "IpPermissions.1.IpRanges.1.Description": {what},
		"IpPermissions.1.Ipv6Ranges.1.CidrIpv6": {"::/0"}, "IpPermissions.1.Ipv6Ranges.1.Description": {what}}
	err := p.c.query(ctx, k, "ec2", region, v, nil)
	if codeOf(err) == "InvalidPermission.Duplicate" {
		return nil
	}
	return inRegion(region, "ec2:AuthorizeSecurityGroupIngress", err)
}

// ensureDNS returns the DNS group of vpc with UDP and TCP 53 open to
// everyone (a rule an operator narrowed is kept as it is).
func (p *Provider) ensureDNS(ctx context.Context, k keys, region, vpc string) (string, error) {
	g, err := p.ensureGroup(ctx, k, region, vpc, DNSGroup, "", "Eridian nameserver (UDP and TCP 53), attached only while the nameserver is on")
	if err != nil {
		return "", err
	}
	for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
		if !g.opensProto(proto, apiv1.NameserverPort) {
			if err := p.authorizeProto(ctx, k, region, g.ID, proto, apiv1.NameserverPort, "Eridian nameserver"); err != nil {
				return "", err
			}
		}
	}
	return g.ID, nil
}

// xmlENI is a network interface in DescribeInstances.
type xmlENI struct {
	ID          string   `xml:"networkInterfaceId"`
	DeviceIndex int      `xml:"attachment>deviceIndex"`
	Groups      []string `xml:"groupSet>item>groupId"`
	PublicIP    string   `xml:"association>publicIp"`
	IPOwner     string   `xml:"association>ipOwnerId"`
}

type xmlNSInstance struct {
	ID    string   `xml:"instanceId"`
	State string   `xml:"instanceState>name"`
	VPC   string   `xml:"vpcId"`
	IP    string   `xml:"ipAddress"`
	ENIs  []xmlENI `xml:"networkInterfaceSet>item"`
}

// NameserverFirewall implements cloud.NameserverFirewall.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if !regionRe.MatchString(srv.Region) || !instanceIDRe.MatchString(srv.InstanceID) {
		return cloud.NameserverAccess{}, invalid("instance_id", "aws: %q in %q is not an instance", srv.InstanceID, srv.Region)
	}
	var out struct {
		Instances []xmlNSInstance `xml:"reservationSet>item>instancesSet>item"`
	}
	err = p.c.query(ctx, k, "ec2", srv.Region, url.Values{"Action": {"DescribeInstances"}, "InstanceId.1": {srv.InstanceID}}, &out)
	if codeOf(err) == "InvalidInstanceID.NotFound" || (err == nil && len(out.Instances) == 0) {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "aws: instance %s no longer exists in %s", srv.InstanceID, srv.Region))
	}
	if err != nil {
		return cloud.NameserverAccess{}, inRegion(srv.Region, "ec2:DescribeInstances", err)
	}
	inst := out.Instances[0]
	var eni *xmlENI
	for i := range inst.ENIs {
		if inst.ENIs[i].DeviceIndex == 0 {
			eni = &inst.ENIs[i]
		}
	}
	if eni == nil || inst.VPC == "" {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "aws: instance %s has no primary network interface in a VPC", srv.InstanceID))
	}
	acc := cloud.NameserverAccess{Address: inst.IP}
	if acc.Address == "" {
		acc.Address = eni.PublicIP
	}
	// An Elastic IP is owned by the account; an auto-assigned public
	// address is owned by "amazon" and released when the instance stops.
	acc.AddressFixed = acc.Address != "" && eni.IPOwner != "" && eni.IPOwner != "amazon"
	if !acc.AddressFixed {
		acc.AddressLost = "stopped or replaced"
	}
	found, err := p.findGroups(ctx, k, srv.Region, inst.VPC, []string{DNSGroup})
	if err != nil {
		return cloud.NameserverAccess{}, inRegion(srv.Region, "ec2:DescribeSecurityGroups", err)
	}
	g, exists := found[DNSGroup]
	attached := exists && slices.Contains(eni.Groups, g.ID)
	groups := slices.Clone(eni.Groups)
	switch {
	case open:
		id, err := p.ensureDNS(ctx, k, srv.Region, inst.VPC)
		if err != nil {
			return cloud.NameserverAccess{}, err
		}
		if !slices.Contains(groups, id) {
			if len(groups) >= 5 {
				return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
					"aws: network interface %s of %s already has %d security groups (the default limit is 5); remove one or open UDP and TCP 53 in one of them by hand", eni.ID, srv.InstanceID, len(groups)))
			}
			if err := p.setGroups(ctx, k, srv.Region, eni.ID, append(groups, id)); err != nil {
				return cloud.NameserverAccess{}, err
			}
			p.log.Info("aws: nameserver group attached", "region", srv.Region, "instance", srv.InstanceID, "group", id)
		}
		acc.Entries = cloud.NameserverEntries(DNSGroup, apiv1.CloudFirewallSecurityGroup, apiv1.CloudFirewallReuse, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
		for i := range acc.Entries {
			acc.Entries[i].Scope = "vpc " + inst.VPC
		}
	case attached:
		keep := slices.DeleteFunc(groups, func(x string) bool { return x == g.ID })
		if len(keep) == 0 {
			return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"aws: %s is the only security group of %s; attach another group before closing port 53", DNSGroup, eni.ID))
		}
		if err := p.setGroups(ctx, k, srv.Region, eni.ID, keep); err != nil {
			return cloud.NameserverAccess{}, err
		}
		p.log.Info("aws: nameserver group detached", "region", srv.Region, "instance", srv.InstanceID, "group", g.ID)
	}
	return acc, nil
}

// setGroups replaces the security groups of a network interface.
func (p *Provider) setGroups(ctx context.Context, k keys, region, eni string, groups []string) error {
	v := url.Values{"Action": {"ModifyNetworkInterfaceAttribute"}, "NetworkInterfaceId": {eni}}
	for i, g := range groups {
		v.Set(fmt.Sprintf("SecurityGroupId.%d", i+1), g)
	}
	return inRegion(region, "ec2:ModifyNetworkInterfaceAttribute", p.c.query(ctx, k, "ec2", region, v, nil))
}

// nameserverPlan is the plan entry pair for the DNS group of a VPC.
func nameserverPlan(vpc string, found map[string]xmlGroup) []apiv1.CloudFirewallEntry {
	action, note := apiv1.CloudFirewallCreate, ""
	g, ok := found[DNSGroup]
	entries := cloud.NameserverEntries(DNSGroup, apiv1.CloudFirewallSecurityGroup, apiv1.CloudFirewallUnknown, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
	for i := range entries {
		e := &entries[i]
		if vpc != "" {
			e.Scope = "vpc " + vpc
			switch {
			case !ok:
				e.Action = action
			case g.opensProto(e.Protocol, apiv1.NameserverPort):
				e.Action, note = apiv1.CloudFirewallReuse, "existing group "+g.ID+" is used as it is"
				e.Sources = g.sourcesProto(e.Protocol, apiv1.NameserverPort)
			default:
				e.Action, note = apiv1.CloudFirewallCreate, "adds the rule to existing group "+g.ID
			}
			if note != "" {
				e.Note += "; " + note
			}
		}
	}
	return entries
}

// sourcesProto is sources for proto.
func (g xmlGroup) sourcesProto(proto string, port int) []string {
	var out []string
	for _, r := range g.Perms {
		if !protoMatches(r.Protocol, proto) || (r.Protocol != "-1" && (r.From > port || port > r.To)) {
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
