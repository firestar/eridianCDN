package aws

import (
	"context"
	"net/url"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Probe outcomes.
type probeState int

const (
	probeAllowed    probeState = iota // DryRunOperation (or a read that worked)
	probeDenied                       // UnauthorizedOperation / AccessDenied
	probeUnverified                   // any other answer: neither proof
)

// probeImageParam is the public SSM parameter the access check reads (and
// whose AMI makes the RunInstances probe realistic).
const probeImageParam = "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"

// Validate checks the keys with STS GetCallerIdentity, then probes each
// required action. EC2 actions run with DryRun and the shapes Create
// uses (the first real subnet, the account's default security group,
// TagSpecifications, a gp3 encrypted boot disk): DryRunOperation means
// allowed, UnauthorizedOperation or AccessDenied missing, and every other
// answer (an account without a default VPC, an unknown test resource ...)
// unverified, never passed. ec2:CreateTags is checked as tag-on-create
// (ec2:CreateAction=RunInstances), the only way Eridian tags. SSM and
// the Price List API are probed with one real read. Nothing is created.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	c, k, err := parseCredential(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	region := homeRegion(c)
	var id struct {
		Account string `xml:"GetCallerIdentityResult>Account"`
	}
	if err := p.c.query(ctx, k, "sts", region, url.Values{"Action": {"GetCallerIdentity"}}, &id); err != nil {
		return cloud.Access{}, classify(err)
	}
	if !accountRe.MatchString(id.Account) {
		return cloud.Access{}, apiv1.NewError(apiv1.CodeUnavailable, "aws sts: unexpected GetCallerIdentity response")
	}
	state := map[string]probeState{}
	judge := func(err error) (probeState, error) {
		switch code := codeOf(err); {
		case err == nil, code == "DryRunOperation":
			return probeAllowed, nil
		case deniedCodes[code]:
			return probeDenied, nil
		case code == "AuthFailure" || code == "OptInRequired" || code == "Blocked" || code == "InvalidClientTokenId" ||
			code == "SignatureDoesNotMatch" || code == "ExpiredToken" || code == "UnrecognizedClientException":
			// The keys stopped working (or the home region is off).
			return 0, classify(err)
		case code == "" && !retryable(err) && err != nil:
			return 0, classify(err)
		default:
			p.log.Debug("aws permission probe unverified", "code", code)
			return probeUnverified, nil
		}
	}

	// Real inputs: an Ubuntu AMI (via SSM, which is itself probed), its
	// root device, the first subnet and its VPC's default security group.
	image, root := "ami-00000000000000000", "/dev/sda1"
	vals, serr := p.ssmParameters(ctx, k, region, []string{probeImageParam})
	if state["ssm:GetParameters"], err = judge(serr); err != nil {
		return cloud.Access{}, err
	}
	if v := vals[probeImageParam]; amiRe.MatchString(v) {
		image = v
	} else if imgs, err := p.officialImages(ctx, k, region, []imageFamily{mustFamily("ubuntu-24.04")}); err == nil {
		for _, im := range imgs {
			if im.arch() == "amd64" {
				image = im.ImageID
			}
		}
	}
	if im, err := p.image(ctx, k, region, image); err == nil {
		root = im.RootDeviceName
	}
	subnet, vpc, group := "", "", "sg-00000000000000000"
	if subs, err := p.describeSubnets(ctx, k, region); err == nil && len(subs) > 0 {
		subnet, vpc = subs[0].ID, subs[0].VPC
		var res struct {
			Groups []xmlGroup `xml:"securityGroupInfo>item"`
		}
		if p.c.query(ctx, k, "ec2", region, url.Values{"Action": {"DescribeSecurityGroups"}, "Filter.1.Name": {"vpc-id"}, "Filter.1.Value.1": {vpc},
			"Filter.2.Name": {"group-name"}, "Filter.2.Value.1": {"default"}}, &res) == nil && len(res.Groups) > 0 && groupRe.MatchString(res.Groups[0].ID) {
			group = res.Groups[0].ID
		}
	}

	run := func(tagged bool) url.Values {
		v := url.Values{"Action": {"RunInstances"}, "ImageId": {image}, "InstanceType": {"t3.micro"}, "MinCount": {"1"}, "MaxCount": {"1"},
			"BlockDeviceMapping.1.DeviceName": {root}, "BlockDeviceMapping.1.Ebs.VolumeSize": {"16"},
			"BlockDeviceMapping.1.Ebs.VolumeType": {"gp3"}, "BlockDeviceMapping.1.Ebs.Encrypted": {"true"},
			"BlockDeviceMapping.1.Ebs.DeleteOnTermination": {"true"}, "MetadataOptions.HttpTokens": {"required"}}
		if subnet != "" {
			v.Set("NetworkInterface.1.DeviceIndex", "0")
			v.Set("NetworkInterface.1.SubnetId", subnet)
			v.Set("NetworkInterface.1.SecurityGroupId.1", group)
		}
		if tagged {
			setTags(v, map[string]string{"Name": "eridian-access-check", "eridian-provision": "access-check"}, "instance", "volume")
		}
		return v
	}
	createGroup := url.Values{"Action": {"CreateSecurityGroup"}, "GroupName": {"eridian-access-check"},
		"GroupDescription": {"Eridian access check (dry run, never created)"}}
	if vpc != "" {
		createGroup.Set("VpcId", vpc)
	}
	probes := []struct {
		action string
		params url.Values
	}{
		{"ec2:DescribeRegions", url.Values{"Action": {"DescribeRegions"}}},
		{"ec2:DescribeImages", url.Values{"Action": {"DescribeImages"}, "Owner.1": {"self"}}},
		{"ec2:DescribeInstanceTypes", url.Values{"Action": {"DescribeInstanceTypes"}, "InstanceType.1": {"t3.micro"}}},
		{"ec2:DescribeInstanceTypeOfferings", url.Values{"Action": {"DescribeInstanceTypeOfferings"}}},
		{"ec2:DescribeSubnets", url.Values{"Action": {"DescribeSubnets"}}},
		{"ec2:DescribeRouteTables", url.Values{"Action": {"DescribeRouteTables"}}},
		{"ec2:DescribeSecurityGroups", url.Values{"Action": {"DescribeSecurityGroups"}}},
		{"ec2:CreateSecurityGroup", createGroup},
		{"ec2:AuthorizeSecurityGroupIngress", url.Values{"Action": {"AuthorizeSecurityGroupIngress"}, "GroupId": {group},
			"IpPermissions.1.IpProtocol": {"tcp"}, "IpPermissions.1.FromPort": {"7401"}, "IpPermissions.1.ToPort": {"7401"},
			"IpPermissions.1.IpRanges.1.CidrIp": {"0.0.0.0/0"}}},
		{"ec2:RevokeSecurityGroupIngress", url.Values{"Action": {"RevokeSecurityGroupIngress"}, "GroupId": {group},
			"IpPermissions.1.IpProtocol": {"tcp"}, "IpPermissions.1.FromPort": {"22"}, "IpPermissions.1.ToPort": {"22"},
			"IpPermissions.1.IpRanges.1.CidrIp": {"192.0.2.1/32"}}},
		{"ec2:DescribeInstances", url.Values{"Action": {"DescribeInstances"}}},
		{"ec2:GetConsoleOutput", url.Values{"Action": {"GetConsoleOutput"}, "InstanceId": {"i-00000000000000000"}}},
		{"ec2:RunInstances", run(true)},
		{"ec2:TerminateInstances", url.Values{"Action": {"TerminateInstances"}, "InstanceId.1": {"i-00000000000000000"}}},
	}
	for _, pr := range probes {
		pr.params.Set("DryRun", "true")
		if state[pr.action], err = judge(p.c.query(ctx, k, "ec2", region, pr.params, nil)); err != nil {
			return cloud.Access{}, err
		}
	}
	// RunInstances was probed with tags. Allowed: tag-on-create works
	// too. Denied: without tags tells whether launching or tagging is
	// what the policy refuses.
	switch state["ec2:RunInstances"] {
	case probeAllowed:
		state["ec2:CreateTags"] = probeAllowed
	case probeUnverified:
		state["ec2:CreateTags"] = probeUnverified
	case probeDenied:
		v := run(false)
		v.Set("DryRun", "true")
		untagged, err := judge(p.c.query(ctx, k, "ec2", region, v, nil))
		if err != nil {
			return cloud.Access{}, err
		}
		switch untagged {
		case probeAllowed:
			state["ec2:RunInstances"], state["ec2:CreateTags"] = probeAllowed, probeDenied
		case probeDenied:
			state["ec2:CreateTags"] = probeUnverified // cannot tell while launching is refused
		default:
			state["ec2:RunInstances"], state["ec2:CreateTags"] = probeUnverified, probeUnverified
		}
	}
	var out priceResponse
	perr := p.c.jsonCall(ctx, k, "pricing", pricingRegion, "AWSPriceListService.GetProducts",
		priceRequest{ServiceCode: "AmazonEC2", FormatVersion: "aws_v1", MaxResults: 1,
			Filters: []priceFilter{tm("regionCode", region)}}, &out)
	if deniedCodes[codeOf(perr)] {
		state["pricing:GetProducts"] = probeDenied
	} else if perr != nil {
		p.log.Debug("aws pricing probe unverified", "code", codeOf(perr))
		state["pricing:GetProducts"] = probeUnverified
	} else {
		state["pricing:GetProducts"] = probeAllowed
	}
	acc := cloud.Access{ProviderAccount: id.Account}
	for _, a := range requiredActions {
		switch state[a] {
		case probeDenied:
			acc.Missing = append(acc.Missing, a)
		case probeUnverified:
			acc.Unverified = append(acc.Unverified, a)
		}
	}
	return acc, nil
}

func mustFamily(id string) imageFamily {
	f, ok := familyByID(id)
	if !ok {
		panic("aws: unknown image family " + id)
	}
	return f
}
