// Package awsmock is an in-process stand-in for the EC2, STS, SSM and
// Price List APIs the AWS adapter calls: it checks request signatures,
// keeps instances and security groups in memory, honours ClientToken
// idempotency and DryRun, paginates like AWS, and injects throttling, lost
// responses, eventual consistency, denied permissions, region-wide denials
// (an SCP), inconclusive DryRun answers and slow pricing. Nothing reaches
// AWS.
//
// It is shared by the adapter's tests (internal/cloud/aws) and the browser
// fixture (tools/cloudfixture -mock-apis). It must never be imported by
// the shipped binary: only _test.go files and tools/ use it.
package awsmock

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fixture credentials and accounts (never real keys).
const (
	AccessKey     = "AKIAMOCKMOCKMOCK0001"
	Secret        = "mock-secret-access-key-do-not-use-0001"
	Account       = "123456789012"
	OtherAccount  = "210987654321" // an account sharing an AMI
	AmazonOwnerID = "137112412989"
)

// API facts the mock checks requests against. The adapter's tests assert
// they equal the adapter's own constants.
const (
	EC2Version      = "2016-11-15"
	STSVersion      = "2011-06-15"
	ProbeImageParam = "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
	ImageTag        = "eridian-image"

	OwnerCanonical = "099720109477"
	OwnerDebian    = "136693071363"
	OwnerAmazon    = "amazon"
	OwnerRedHat    = "309956199498"
	OwnerRocky     = "792107900819"
	OwnerAlma      = "764336703387"
	OwnerSUSE      = "013907871322"
)

// Fixture image, subnet and VPC IDs.
const (
	AMIOld      = "ami-0aaa00000000000a1"
	AMIUbuntu   = "ami-0aaa00000000000a2"
	AMIArm      = "ami-0bbb00000000000b1"
	AMIJammy    = "ami-0aaa00000000000a3"
	AMIDebian   = "ami-0de0000000000d121"
	AMIDebArm   = "ami-0de0000000000d122"
	AMIAL2023   = "ami-0a12023000000a201"
	AMIAL2023A  = "ami-0a12023000000a202"
	AMIRHEL     = "ami-0e1900000000000e1"
	AMIRocky    = "ami-0c0c900000000c091"
	AMIAlma     = "ami-0a1a900000000a191"
	AMISLES     = "ami-05e5150000000e151"
	AMISLESBYOS = "ami-05e5150000000e152"
	AMIWindows  = "ami-0ccc00000000000c1"
	AMISelf     = "ami-0ddd00000000000d1"
	AMISelfRaw  = "ami-0ddd00000000000d2"
	AMIShared   = "ami-0dd5000000000d5a1"
	AMIMarket   = "ami-0fa0000000000fa01"
	AMII386     = "ami-0386000000000a386"
	SubnetUSE   = "subnet-0a10000001"
	SubnetNAT   = "subnet-0a10000002"
	SubnetIso   = "subnet-0a10000003"
	SubnetFRA   = "subnet-0b20000001"
	VPCUSE      = "vpc-0a100001"
	VPCFRA      = "vpc-0b200001"
)

// Inst is an instance RunInstances created.
type Inst struct {
	ID, Region, State, Token, Reason string
	Params                           url.Values
	UserData                         string
	// PublicIP is set for instances in a public subnet (or with
	// AssociatePublicIpAddress); Platform is "windows" for Windows images;
	// Console is what GetConsoleOutput returns (set with SetConsole).
	PublicIP, Platform, Console string
	// VPC and Groups are the instance's VPC and the security groups of
	// its primary network interface (RunInstances, then
	// ModifyNetworkInterfaceAttribute); ElasticIP marks PublicIP as an
	// Elastic IP (owned by the account, kept on stop).
	VPC       string
	Groups    []string
	ElasticIP bool
}

// Fail is a queued failure answer.
type Fail struct {
	Status int
	Code   string
}

// Group is a security group.
type Group struct {
	ID, Name, VPC, Region string
	Ports                 []int
	// UDPPorts are UDP ports open to 0.0.0.0/0 and ::/0 (card D5).
	UDPPorts []int
	Tags                  map[string]string
	// Sources replaces the 0.0.0.0/0 + ::/0 ranges DescribeSecurityGroups
	// reports for every port (an operator narrowed them).
	Sources []string
	// Rules are single-source rules by port (the controller access group,
	// card PD2).
	Rules map[int][]string
}

type subnet struct {
	id, vpc, az, cidr, name string
	mapPublic               bool
	table                   string // explicit route table ("" = VPC main)
}

type routeTable struct {
	id, vpc string
	main    bool
	target  string // default route target: igw-…, nat-…, "" none
}

// Server is the mock. Lock Mu (or use Set) to change its fields while it
// serves.
type Server struct {
	Mu        sync.Mutex
	Insts     map[string]*Inst
	Order     []string
	ByToken   map[string]string
	Serial    int
	Calls     map[string]int
	Fail      map[string][]Fail // queued failures per action
	Lose      map[string]int    // process, then answer 500
	Denied    map[string]bool   // action -> UnauthorizedOperation / AccessDenied
	DryAnswer map[string]string // action -> code DryRun answers instead of DryRunOperation
	RegionOff map[string]bool   // region -> every EC2 call denied (service control policy)
	Hide      int               // DescribeInstances by ID misses new instances this many times
	HideSG    int               // DescribeSecurityGroups misses existing groups this many times
	// OnRun is called (in its own goroutine) for every new instance.
	OnRun     func(inst Inst)
	PageSize  int
	SigErrors int
	// PublicIPFor, when set, picks the public address of the serial-th
	// instance (the PD6 lab maps instances onto real VM containers).
	PublicIPFor func(serial int) string

	Regions    [][2]string // name, optInStatus
	BulkTypes  int         // extra generated instance types offered in us-east-1
	subnets    map[string][]subnet
	tables     map[string][]routeTable
	Groups     map[string]*Group
	GroupOrder []string
	SSM        map[string]string // parameter -> value (every region)
	Subscribed map[string]bool   // marketplace product codes subscribed
	PriceDelay time.Duration
	// TagsOnlyOnRun models a policy allowing ec2:CreateTags only with
	// ec2:CreateAction=RunInstances.
	TagsOnlyOnRun bool
	Runs          []url.Values // every non-DryRun RunInstances request
	DryRuns       []url.Values // every DryRun request that got past the permission check
}

// New returns a mock with the fixture regions, subnets, route tables,
// default security groups and SSM parameters. Serve it with
// httptest.NewServer (tests) or an http.Server on a loopback listener.
func New() *Server {
	m := &Server{Insts: map[string]*Inst{}, ByToken: map[string]string{}, Calls: map[string]int{},
		Fail: map[string][]Fail{}, Lose: map[string]int{}, Denied: map[string]bool{}, DryAnswer: map[string]string{},
		RegionOff: map[string]bool{}, PageSize: 2, Groups: map[string]*Group{}, Subscribed: map[string]bool{}}
	m.Regions = [][2]string{{"us-east-1", "opt-in-not-required"}, {"eu-central-1", "opt-in-not-required"},
		{"us-west-2", "opt-in-not-required"}, {"af-south-1", "not-opted-in"}, {"ap-southeast-9", "not-opted-in"}}
	m.subnets = map[string][]subnet{
		"us-east-1": {
			{SubnetUSE, VPCUSE, "us-east-1a", "10.0.1.0/24", "edge-a", false, "rtb-0a100001"},
			{SubnetNAT, VPCUSE, "us-east-1b", "10.0.2.0/24", "", false, ""},
			{SubnetIso, VPCUSE, "us-east-1c", "10.0.3.0/24", "isolated", false, "rtb-0a100003"},
		},
		"eu-central-1": {{SubnetFRA, VPCFRA, "eu-central-1a", "10.1.1.0/24", "fra-a", true, ""}},
		// us-west-2 has no subnets (and no default VPC).
	}
	m.tables = map[string][]routeTable{
		"us-east-1": {{"rtb-0a100001", VPCUSE, false, "igw-0a100001"}, {"rtb-0a100002", VPCUSE, true, "nat-0a1000000000001"},
			{"rtb-0a100003", VPCUSE, false, ""}},
		"eu-central-1": {{"rtb-0b200001", VPCFRA, true, "igw-0b200001"}},
	}
	for _, v := range [][2]string{{"us-east-1", VPCUSE}, {"eu-central-1", VPCFRA}} {
		m.AddGroup(v[0], v[1], "default", nil)
	}
	m.SSM = map[string]string{
		ProbeImageParam: AMIUbuntu,
		"/aws/service/canonical/ubuntu/server/24.04/stable/current/arm64/hvm/ebs-gp3/ami-id": AMIArm,
		"/aws/service/debian/release/12/latest/amd64":                                        AMIDebian,
		"/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64":              AMIAL2023,
		"/aws/service/ami-windows-latest/Windows_Server-2022-English-Full-Base":              AMIWindows,
		"/aws/service/global-infrastructure/regions/us-east-1/longName":                      "US East (N. Virginia)",
		"/aws/service/global-infrastructure/regions/eu-central-1/longName":                   "Europe (Frankfurt)",
	}
	return m
}

// Endpoint returns the adapter's Options.Endpoint for a mock served at
// base (no trailing slash).
func Endpoint(base string) func(service, region string) string {
	return func(service, region string) string { return base + "/" + service + "/" + region + "/" }
}

// AddGroup adds a security group (Mu held or the mock not serving yet).
func (m *Server) AddGroup(region, vpc, name string, ports []int) *Group {
	g := &Group{ID: fmt.Sprintf("sg-0%015x", len(m.Groups)+1), Name: name, VPC: vpc, Region: region, Ports: ports, Tags: map[string]string{}, Rules: map[int][]string{}}
	m.Groups[g.ID] = g
	m.GroupOrder = append(m.GroupOrder, g.ID)
	return g
}

// Group finds the security group named name in vpc.
func (m *Server) Group(vpc, name string) *Group {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, id := range m.GroupOrder {
		if g := m.Groups[id]; g.VPC == vpc && g.Name == name {
			return g
		}
	}
	return nil
}

// Count is how often action was called.
func (m *Server) Count(action string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.Calls[action]
}

// Instances lists instances in creation order.
func (m *Server) Instances() []Inst {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Inst
	for _, id := range m.Order {
		out = append(out, *m.Insts[id])
	}
	return out
}

// SetState sets an instance's state ("running", "terminated" …).
func (m *Server) SetState(id, state string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.Insts[id].State = state
}

// Set runs fn with Mu held.
func (m *Server) Set(fn func(m *Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// ServeHTTP answers /<service>/<region>/ requests.
func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	service, region := parts[0], parts[1]
	body, _ := io.ReadAll(r.Body)
	if !m.checkSignature(r, body, service, region) {
		m.Mu.Lock()
		m.SigErrors++
		m.Mu.Unlock()
		if service == "pricing" || service == "ssm" {
			jsonErr(w, 403, "UnrecognizedClientException", "The security token included in the request is invalid.")
			return
		}
		xmlErr(w, service, 401, "AuthFailure", "AWS was not able to validate the provided access credentials")
		return
	}
	switch service {
	case "pricing":
		m.pricing(w, r, body)
	case "ssm":
		m.ssmCall(w, r, body)
	case "sts", "ec2":
		form, err := url.ParseQuery(string(body))
		if err != nil {
			xmlErr(w, service, 400, "MalformedQueryString", "bad body")
			return
		}
		m.query(w, service, region, form)
	default:
		http.NotFound(w, r)
	}
}

// checkSignature re-signs the request with the mock's key and compares.
func (m *Server) checkSignature(r *http.Request, body []byte, service, region string) bool {
	auth := r.Header.Get("Authorization")
	date, err := time.Parse(amzDate, r.Header.Get("X-Amz-Date"))
	if err != nil || !strings.Contains(auth, "Credential="+AccessKey+"/"+date.Format("20060102")+"/"+region+"/"+service+"/aws4_request") {
		return false
	}
	c, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for k, v := range r.Header {
		if k != "Authorization" {
			c.Header[k] = v
		}
	}
	sign(c, body, AccessKey, Secret, region, service, date)
	return c.Header.Get("Authorization") == auth
}

func xmlErr(w http.ResponseWriter, service string, status int, code, msg string) {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	if service == "sts" {
		fmt.Fprintf(w, `<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>req-1</RequestId></ErrorResponse>`, code, html.EscapeString(msg))
		return
	}
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>%s</Code><Message>%s</Message></Error></Errors><RequestID>req-1</RequestID></Response>`, code, html.EscapeString(msg))
}

func jsonErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws.service#" + code, "message": msg})
}

// injected pops a queued failure for action.
func (m *Server) injected(action string) *Fail {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.Calls[action]++
	if q := m.Fail[action]; len(q) > 0 {
		m.Fail[action] = q[1:]
		return &q[0]
	}
	return nil
}

// ---- fixtures ----

type image struct {
	id, name, owner, arch, platform, created, root string
	size                                           int
	tagged                                         bool
	product                                        string // marketplace product code
}

// WinAMI is the fixture Windows Server AMI of a year and edition (Full,
// Core).
func WinAMI(year, edition string) string {
	n := map[string]string{"2016": "6", "2019": "9", "2022": "2", "2025": "5"}[year]
	if edition == "Core" {
		return "ami-0c0e00000000000c" + n
	}
	return "ami-0c0f00000000000c" + n
}

func images() []image {
	imgs := []image{
		{AMIOld, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20240101", OwnerCanonical, "x86_64", "", "2024-01-01T00:00:00.000Z", "/dev/sda1", 8, false, ""},
		{AMIUbuntu, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20240601", OwnerCanonical, "x86_64", "", "2024-06-01T00:00:00.000Z", "/dev/sda1", 8, false, ""},
		{AMIArm, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-arm64-server-20240601", OwnerCanonical, "arm64", "", "2024-06-01T00:00:00.000Z", "/dev/sda1", 8, false, ""},
		{AMIJammy, "ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-server-20240501", OwnerCanonical, "x86_64", "", "2024-05-01T00:00:00.000Z", "/dev/sda1", 8, false, ""},
		{AMIDebian, "debian-12-amd64-20240601-1700", OwnerDebian, "x86_64", "", "2024-06-01T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{AMIDebArm, "debian-12-arm64-20240601-1700", OwnerDebian, "arm64", "", "2024-06-01T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{"ami-0de0000000000d123", "debian-12-backports-amd64-20240701-1700", OwnerDebian, "x86_64", "", "2024-07-01T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{AMIAL2023, "al2023-ami-2023.5.20240624.0-kernel-6.1-x86_64", OwnerAmazon, "x86_64", "", "2024-06-24T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{AMIAL2023A, "al2023-ami-2023.5.20240624.0-kernel-6.1-arm64", OwnerAmazon, "arm64", "", "2024-06-24T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{AMIRHEL, "RHEL-9.4.0_HVM-20240605-x86_64-82-Hourly2-GP3", OwnerRedHat, "x86_64", "", "2024-06-05T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{"ami-0e1900000000000e2", "RHEL-9.4.0_HVM-20240605-x86_64-82-Access2-GP3", OwnerRedHat, "x86_64", "", "2024-06-06T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{AMIRocky, "Rocky-9-EC2-Base-9.4-20240523.0.x86_64", OwnerRocky, "x86_64", "", "2024-05-23T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{AMIAlma, "AlmaLinux OS 9.4.20240507 x86_64", OwnerAlma, "x86_64", "", "2024-05-07T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{AMISLES, "suse-sles-15-sp6-v20240617-hvm-ssd-x86_64", OwnerSUSE, "x86_64", "", "2024-06-17T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{AMISLESBYOS, "suse-sles-15-sp6-byos-v20240618-hvm-ssd-x86_64", OwnerSUSE, "x86_64", "", "2024-06-18T00:00:00.000Z", "/dev/sda1", 10, false, ""},
		{AMISelf, "eridian-node-1.2.0", "self", "x86_64", "", "2024-07-01T00:00:00.000Z", "/dev/xvda", 20, true, ""},
		{AMISelfRaw, "team-base-image", "self", "x86_64", "", "2024-07-02T00:00:00.000Z", "/dev/xvda", 20, false, ""},
		{AMIShared, "partner-golden-debian-12", "shared", "arm64", "", "2024-07-03T00:00:00.000Z", "/dev/xvda", 8, false, ""},
		{AMIMarket, "vendor-appliance-3.1", "marketplace", "x86_64", "", "2024-05-05T00:00:00.000Z", "/dev/xvda", 8, false, "prod8vendor"},
		{AMII386, "legacy-i386", "self", "i386", "", "2015-01-01T00:00:00.000Z", "/dev/sda1", 8, false, ""},
	}
	for _, y := range []string{"2016", "2019", "2022", "2025"} {
		for _, e := range []string{"Full", "Core"} {
			id := WinAMI(y, e)
			if y == "2022" && e == "Full" {
				id = AMIWindows
			}
			imgs = append(imgs, image{id, "Windows_Server-" + y + "-English-" + e + "-Base-2024.06.12", OwnerAmazon, "x86_64", "windows",
				"2024-06-12T00:00:00.000Z", "/dev/sda1", 30, false, ""})
		}
	}
	return imgs
}

// ImageArch is the architecture of a fixture AMI ("x86_64", "arm64", …;
// "" when unknown).
func ImageArch(id string) string {
	for _, im := range images() {
		if im.id == id {
			return im.arch
		}
	}
	return ""
}

type instanceType struct {
	name, arch string
	vcpu, mem  int
	gpus       int
	gpuName    string
	inference  bool
}

var baseTypes = []instanceType{
	{"t3.micro", "x86_64", 2, 1024, 0, "", false}, {"t3.medium", "x86_64", 2, 4096, 0, "", false},
	{"t4g.medium", "arm64", 2, 4096, 0, "", false}, {"m7i.large", "x86_64", 2, 8192, 0, "", false},
	{"g5.xlarge", "x86_64", 4, 16384, 1, "A10G", false}, {"inf2.xlarge", "x86_64", 4, 16384, 0, "", true},
	{"mac2.metal", "arm64_mac", 12, 16384, 0, "", false},
}

func (m *Server) types() []instanceType {
	out := append([]instanceType(nil), baseTypes...)
	for i := range m.BulkTypes {
		arch := "x86_64"
		if i%3 == 0 {
			arch = "arm64"
		}
		out = append(out, instanceType{fmt.Sprintf("bulk%d.xlarge", i), arch, 4, 16384, 0, "", false})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *Server) offered(region string) []string {
	switch region {
	case "us-east-1":
		var out []string
		for _, t := range m.types() {
			out = append(out, t.name)
		}
		return out
	case "eu-central-1":
		return []string{"m7i.large", "t3.medium", "t3.micro"}
	case "us-west-2":
		return []string{"t3.medium", "t3.micro"}
	}
	return nil
}

// Hourly USD list prices: linux, windows; gp3 per GB-month.
var prices = map[string]struct {
	linux, windows map[string]string
	gp3            string
}{
	"us-east-1": {map[string]string{"t3.medium": "0.0416000000", "t4g.medium": "0.0336000000", "m7i.large": "0.1008000000", "t3.micro": "0.0104000000", "g5.xlarge": "1.0060000000"},
		map[string]string{"t3.medium": "0.0600000000", "m7i.large": "0.1928000000"}, "0.0800000000"},
	"eu-central-1": {map[string]string{"t3.medium": "0.0480000000", "m7i.large": "0.1159000000"},
		map[string]string{"t3.medium": "0.0664000000"}, "0.0952000000"},
	"us-west-2": {map[string]string{"t3.medium": "0.0416000000"}, map[string]string{}, "0.0800000000"},
}

func values(form url.Values, prefix string) []string {
	var out []string
	for i := 1; ; i++ {
		v, ok := form[prefix+strconv.Itoa(i)]
		if !ok {
			return out
		}
		out = append(out, v...)
	}
}

// filter returns Filter.N.Value.* for the filter named name.
func filter(form url.Values, name string) ([]string, bool) {
	for i := 1; i < 20; i++ {
		if form.Get(fmt.Sprintf("Filter.%d.Name", i)) == name {
			return values(form, fmt.Sprintf("Filter.%d.Value.", i)), true
		}
	}
	return nil, false
}

func hasTags(form url.Values) bool { return form.Get("TagSpecification.1.ResourceType") != "" }

func (m *Server) query(w http.ResponseWriter, service, region string, form url.Values) {
	action := form.Get("Action")
	want := map[string]string{"sts": STSVersion, "ec2": EC2Version}[service]
	if form.Get("Version") != want {
		xmlErr(w, service, 400, "InvalidAction", "bad version")
		return
	}
	if f := m.injected(action); f != nil {
		xmlErr(w, service, f.Status, f.Code, "injected failure")
		return
	}
	m.Mu.Lock()
	denied := m.Denied[action] || (service == "ec2" && m.RegionOff[region]) ||
		(m.Denied["CreateTags"] && hasTags(form) && (action == "RunInstances" || action == "CreateSecurityGroup")) ||
		(m.TagsOnlyOnRun && (action == "CreateTags" || (action == "CreateSecurityGroup" && hasTags(form))))
	dry := m.DryAnswer[action]
	groupKnown := m.Groups[form.Get("GroupId")] != nil
	m.Mu.Unlock()
	if denied {
		xmlErr(w, service, 403, "UnauthorizedOperation", "You are not authorized to perform this operation. Encoded authorization failure message: xyz")
		return
	}
	if form.Get("DryRun") == "true" {
		m.Mu.Lock()
		m.DryRuns = append(m.DryRuns, form)
		m.Mu.Unlock()
		switch {
		case dry != "":
			xmlErr(w, service, 400, dry, "inconclusive answer")
		case (action == "RunInstances" && form.Get("NetworkInterface.1.SubnetId") == "" && form.Get("SubnetId") == "") ||
			(action == "CreateSecurityGroup" && form.Get("VpcId") == ""):
			xmlErr(w, service, 400, "VPCIdNotSpecified", "No default VPC for this user")
		case (action == "AuthorizeSecurityGroupIngress" || action == "RevokeSecurityGroupIngress") && !groupKnown:
			xmlErr(w, service, 400, "InvalidGroup.NotFound", "The security group does not exist")
		default:
			xmlErr(w, service, 412, "DryRunOperation", "Request would have succeeded, but DryRun flag is set.")
		}
		return
	}
	var b strings.Builder
	w.Header().Set("Content-Type", "text/xml")
	switch action {
	case "GetCallerIdentity":
		fmt.Fprintf(&b, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::%s:user/eridian</Arn><UserId>AIDA</UserId><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, Account, Account)
	case "DescribeRegions":
		b.WriteString(`<DescribeRegionsResponse><regionInfo>`)
		m.Mu.Lock()
		for _, r := range m.Regions {
			if r[1] == "not-opted-in" && form.Get("AllRegions") != "true" {
				continue
			}
			fmt.Fprintf(&b, `<item><regionName>%s</regionName><regionEndpoint>ec2.%s.amazonaws.com</regionEndpoint><optInStatus>%s</optInStatus></item>`, r[0], r[0], r[1])
		}
		m.Mu.Unlock()
		b.WriteString(`</regionInfo></DescribeRegionsResponse>`)
	case "DescribeImages":
		b.WriteString(`<DescribeImagesResponse><imagesSet>`)
		b.WriteString(m.images(region, form))
		b.WriteString(`</imagesSet></DescribeImagesResponse>`)
	case "DescribeInstanceTypes":
		var items []string
		for _, t := range m.types() {
			if names := values(form, "InstanceType."); len(names) > 0 && !contains(names, t.name) {
				continue
			}
			extra := ""
			if t.gpus > 0 {
				extra = fmt.Sprintf(`<gpuInfo><gpus><item><name>%s</name><manufacturer>NVIDIA</manufacturer><count>%d</count></item></gpus></gpuInfo>`, t.gpuName, t.gpus)
			}
			if t.inference {
				extra = `<neuronInfo><neuronDevices><item><count>1</count><name>Inferentia2</name></item></neuronDevices></neuronInfo>`
			}
			items = append(items, fmt.Sprintf(`<item><instanceType>%s</instanceType><currentGeneration>true</currentGeneration><vCpuInfo><defaultVCpus>%d</defaultVCpus></vCpuInfo><memoryInfo><sizeInMiB>%d</sizeInMiB></memoryInfo><processorInfo><supportedArchitectures><item>%s</item></supportedArchitectures></processorInfo>%s</item>`,
				t.name, t.vcpu, t.mem, t.arch, extra))
		}
		page, next := m.pageN(items, form.Get("NextToken"), form.Get("MaxResults"))
		fmt.Fprintf(&b, `<DescribeInstanceTypesResponse><instanceTypeSet>%s</instanceTypeSet>%s</DescribeInstanceTypesResponse>`, page, next)
	case "DescribeInstanceTypeOfferings":
		var items []string
		for _, t := range m.offered(region) {
			items = append(items, `<item><instanceType>`+t+`</instanceType><locationType>region</locationType><location>`+region+`</location></item>`)
		}
		page, next := m.pageN(items, form.Get("NextToken"), form.Get("MaxResults"))
		fmt.Fprintf(&b, `<DescribeInstanceTypeOfferingsResponse><instanceTypeOfferingSet>%s</instanceTypeOfferingSet>%s</DescribeInstanceTypeOfferingsResponse>`, page, next)
	case "DescribeSubnets":
		ids := values(form, "SubnetId.")
		var items []string
		m.Mu.Lock()
		for _, s := range m.subnets[region] {
			if len(ids) > 0 && !contains(ids, s.id) {
				continue
			}
			tag := ""
			if s.name != "" {
				tag = `<tagSet><item><key>Name</key><value>` + s.name + `</value></item></tagSet>`
			}
			items = append(items, fmt.Sprintf(`<item><subnetId>%s</subnetId><vpcId>%s</vpcId><availabilityZone>%s</availabilityZone><cidrBlock>%s</cidrBlock><state>available</state><mapPublicIpOnLaunch>%t</mapPublicIpOnLaunch>%s</item>`,
				s.id, s.vpc, s.az, s.cidr, s.mapPublic, tag))
		}
		m.Mu.Unlock()
		if len(ids) > 0 && len(items) == 0 {
			xmlErr(w, service, 400, "InvalidSubnetID.NotFound", "The subnet ID does not exist")
			return
		}
		page, next := m.page(items, form.Get("NextToken"))
		fmt.Fprintf(&b, `<DescribeSubnetsResponse><subnetSet>%s</subnetSet>%s</DescribeSubnetsResponse>`, page, next)
	case "DescribeRouteTables":
		vpcs, _ := filter(form, "vpc-id")
		var items []string
		m.Mu.Lock()
		for _, t := range m.tables[region] {
			if len(vpcs) > 0 && !contains(vpcs, t.vpc) {
				continue
			}
			var assoc strings.Builder
			if t.main {
				assoc.WriteString(`<item><main>true</main></item>`)
			}
			for _, s := range m.subnets[region] {
				if s.table == t.id {
					fmt.Fprintf(&assoc, `<item><main>false</main><subnetId>%s</subnetId></item>`, s.id)
				}
			}
			routes := `<item><destinationCidrBlock>10.0.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state></item>`
			switch {
			case strings.HasPrefix(t.target, "igw-"):
				routes += `<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>` + t.target + `</gatewayId><state>active</state></item>`
			case strings.HasPrefix(t.target, "nat-"):
				routes += `<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><natGatewayId>` + t.target + `</natGatewayId><state>active</state></item>`
			}
			items = append(items, fmt.Sprintf(`<item><routeTableId>%s</routeTableId><vpcId>%s</vpcId><associationSet>%s</associationSet><routeSet>%s</routeSet></item>`, t.id, t.vpc, assoc.String(), routes))
		}
		m.Mu.Unlock()
		page, next := m.page(items, form.Get("NextToken"))
		fmt.Fprintf(&b, `<DescribeRouteTablesResponse><routeTableSet>%s</routeTableSet>%s</DescribeRouteTablesResponse>`, page, next)
	case "DescribeSecurityGroups":
		vpcs, _ := filter(form, "vpc-id")
		names, _ := filter(form, "group-name")
		m.Mu.Lock()
		hidden := m.HideSG > 0
		if hidden {
			m.HideSG--
		}
		b.WriteString(`<DescribeSecurityGroupsResponse><securityGroupInfo>`)
		for _, id := range m.GroupOrder {
			g := m.Groups[id]
			if hidden || g.Region != region || (len(vpcs) > 0 && !contains(vpcs, g.VPC)) || (len(names) > 0 && !contains(names, g.Name)) {
				continue
			}
			fmt.Fprintf(&b, `<item><groupId>%s</groupId><groupName>%s</groupName><vpcId>%s</vpcId><ipPermissions>`, g.ID, g.Name, g.VPC)
			for _, p := range g.Ports {
				ranges := `<ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges><ipv6Ranges><item><cidrIpv6>::/0</cidrIpv6></item></ipv6Ranges>`
				if len(g.Sources) > 0 {
					ranges = `<ipRanges>`
					for _, s := range g.Sources {
						ranges += `<item><cidrIp>` + s + `</cidrIp></item>`
					}
					ranges += `</ipRanges>`
				}
				fmt.Fprintf(&b, `<item><ipProtocol>tcp</ipProtocol><fromPort>%d</fromPort><toPort>%d</toPort>%s</item>`, p, p, ranges)
			}
			for _, p := range sortedPorts(g.Rules) {
				ranges := ""
				for _, s := range g.Rules[p] {
					if strings.Contains(s, ":") {
						ranges += `<ipv6Ranges><item><cidrIpv6>` + s + `</cidrIpv6></item></ipv6Ranges>`
					} else {
						ranges += `<ipRanges><item><cidrIp>` + s + `</cidrIp></item></ipRanges>`
					}
				}
				fmt.Fprintf(&b, `<item><ipProtocol>tcp</ipProtocol><fromPort>%d</fromPort><toPort>%d</toPort>%s</item>`, p, p, ranges)
			}
			for _, p := range g.UDPPorts {
				fmt.Fprintf(&b, `<item><ipProtocol>udp</ipProtocol><fromPort>%d</fromPort><toPort>%d</toPort><ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges><ipv6Ranges><item><cidrIpv6>::/0</cidrIpv6></item></ipv6Ranges></item>`, p, p)
			}
			b.WriteString(`</ipPermissions></item>`)
		}
		m.Mu.Unlock()
		b.WriteString(`</securityGroupInfo></DescribeSecurityGroupsResponse>`)
	case "CreateSecurityGroup":
		name, vpc := form.Get("GroupName"), form.Get("VpcId")
		if vpc == "" {
			xmlErr(w, service, 400, "VPCIdNotSpecified", "No default VPC")
			return
		}
		if m.Group(vpc, name) != nil {
			xmlErr(w, service, 400, "InvalidGroup.Duplicate", "The security group '"+name+"' already exists for VPC '"+vpc+"'")
			return
		}
		m.Mu.Lock()
		g := m.AddGroup(region, vpc, name, nil)
		for i := 1; form.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i)) != ""; i++ {
			g.Tags[form.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i))] = form.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", i))
		}
		m.Mu.Unlock()
		fmt.Fprintf(&b, `<CreateSecurityGroupResponse><return>true</return><groupId>%s</groupId></CreateSecurityGroupResponse>`, g.ID)
	case "AuthorizeSecurityGroupIngress":
		m.Mu.Lock()
		g := m.Groups[form.Get("GroupId")]
		port, _ := strconv.Atoi(form.Get("IpPermissions.1.FromPort"))
		v4, v6 := form.Get("IpPermissions.1.IpRanges.1.CidrIp"), form.Get("IpPermissions.1.Ipv6Ranges.1.CidrIpv6")
		public := v4 == "0.0.0.0/0" && v6 == "::/0"
		src := v4 + v6
		udp := form.Get("IpPermissions.1.IpProtocol") == "udp"
		dup := g != nil && ((udp && containsInt(g.UDPPorts, port)) || (!udp && public && containsInt(g.Ports, port)) || (!udp && !public && contains(g.Rules[port], src)))
		switch {
		case g == nil || dup:
		case udp && public:
			g.UDPPorts = append(g.UDPPorts, port)
		case udp:
			// Narrow UDP rules are not modelled.
		case public:
			g.Ports = append(g.Ports, port)
		default:
			g.Rules[port] = append(g.Rules[port], src)
		}
		m.Mu.Unlock()
		switch {
		case g == nil:
			xmlErr(w, service, 400, "InvalidGroup.NotFound", "The security group does not exist")
			return
		case dup:
			xmlErr(w, service, 400, "InvalidPermission.Duplicate", "the specified rule already exists")
			return
		}
		b.WriteString(`<AuthorizeSecurityGroupIngressResponse><return>true</return></AuthorizeSecurityGroupIngressResponse>`)
	case "RevokeSecurityGroupIngress":
		m.Mu.Lock()
		g := m.Groups[form.Get("GroupId")]
		port, _ := strconv.Atoi(form.Get("IpPermissions.1.FromPort"))
		src := form.Get("IpPermissions.1.IpRanges.1.CidrIp") + form.Get("IpPermissions.1.Ipv6Ranges.1.CidrIpv6")
		found := false
		if g != nil {
			keep := g.Rules[port][:0]
			for _, s := range g.Rules[port] {
				if s == src {
					found = true
					continue
				}
				keep = append(keep, s)
			}
			g.Rules[port] = keep
		}
		m.Mu.Unlock()
		switch {
		case g == nil:
			xmlErr(w, service, 400, "InvalidGroup.NotFound", "The security group does not exist")
			return
		case !found:
			xmlErr(w, service, 400, "InvalidPermission.NotFound", "The specified rule does not exist in this security group")
			return
		}
		b.WriteString(`<RevokeSecurityGroupIngressResponse><return>true</return></RevokeSecurityGroupIngressResponse>`)
	case "GetConsoleOutput":
		m.Mu.Lock()
		inst, ok := m.Insts[form.Get("InstanceId")]
		out := ""
		// Like a Nitro instance after launch: only Latest=true returns
		// the live console; the buffered snapshot is still empty.
		if ok && form.Get("Latest") == "true" {
			out = base64.StdEncoding.EncodeToString([]byte(inst.Console))
		}
		m.Mu.Unlock()
		if !ok {
			xmlErr(w, service, 400, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		fmt.Fprintf(&b, `<GetConsoleOutputResponse><instanceId>%s</instanceId><output>%s</output></GetConsoleOutputResponse>`, inst.ID, out)
	case "RunInstances":
		if code, msg, ok := m.run(region, form); !ok {
			status := 400
			if code == "InternalError" {
				status = 500
			}
			xmlErr(w, service, status, code, msg)
			return
		} else {
			m.Mu.Lock()
			inst := *m.Insts[m.ByToken[form.Get("ClientToken")]]
			m.Mu.Unlock()
			fmt.Fprintf(&b, `<RunInstancesResponse><reservationId>r-1</reservationId><instancesSet>%s</instancesSet></RunInstancesResponse>`, instXML(inst))
		}
	case "DescribeInstances":
		ids := values(form, "InstanceId.")
		tokens, byToken := filter(form, "client-token")
		m.Mu.Lock()
		var items []string
		missing := false
		for _, id := range ids {
			inst, ok := m.Insts[id]
			if !ok || inst.Region != region {
				missing = true
				continue
			}
			if m.Hide > 0 {
				m.Hide--
				missing = true
				continue
			}
			items = append(items, instXML(*inst))
		}
		if byToken {
			for _, id := range m.Order {
				if inst := m.Insts[id]; inst.Region == region && contains(tokens, inst.Token) {
					items = append(items, instXML(*inst))
				}
			}
		}
		m.Mu.Unlock()
		if missing {
			xmlErr(w, service, 400, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		fmt.Fprintf(&b, `<DescribeInstancesResponse><reservationSet><item><reservationId>r-1</reservationId><instancesSet>%s</instancesSet></item></reservationSet></DescribeInstancesResponse>`, strings.Join(items, ""))
	case "TerminateInstances":
		id := form.Get("InstanceId.1")
		m.Mu.Lock()
		inst, ok := m.Insts[id]
		if ok && inst.Region == region {
			inst.State = "terminated"
		}
		m.Mu.Unlock()
		if !ok {
			xmlErr(w, service, 400, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		fmt.Fprintf(&b, `<TerminateInstancesResponse><instancesSet><item><instanceId>%s</instanceId><currentState><name>shutting-down</name></currentState></item></instancesSet></TerminateInstancesResponse>`, id)
	case "ModifyNetworkInterfaceAttribute":
		// Card D5: replaces the groups of an instance's primary interface
		// (eni-<instance ID suffix>).
		eni := form.Get("NetworkInterfaceId")
		groups := values(form, "SecurityGroupId.")
		m.Mu.Lock()
		var inst *Inst
		for _, x := range m.Insts {
			if ENIOf(x.ID) == eni && x.Region == region {
				inst = x
			}
		}
		bad := ""
		for _, g := range groups {
			if grp := m.Groups[g]; grp == nil || inst == nil || grp.VPC != inst.VPC {
				bad = g
			}
		}
		if inst != nil && bad == "" && len(groups) > 0 {
			inst.Groups = groups
		}
		m.Mu.Unlock()
		switch {
		case inst == nil:
			xmlErr(w, service, 400, "InvalidNetworkInterfaceID.NotFound", "The networkInterface ID '"+eni+"' does not exist")
			return
		case len(groups) == 0:
			xmlErr(w, service, 400, "MissingParameter", "missing SecurityGroupId")
			return
		case bad != "":
			xmlErr(w, service, 400, "InvalidGroup.NotFound", "security group "+bad+" not in the interface's VPC")
			return
		}
		b.WriteString(`<ModifyNetworkInterfaceAttributeResponse><return>true</return></ModifyNetworkInterfaceAttributeResponse>`)
	default:
		xmlErr(w, service, 400, "InvalidAction", "unknown action "+action)
		return
	}
	m.Mu.Lock()
	lose := m.Lose[action] > 0
	if lose {
		m.Lose[action]--
	}
	m.Mu.Unlock()
	if lose {
		xmlErr(w, service, 500, "InternalError", "response lost after processing")
		return
	}
	_, _ = io.WriteString(w, b.String())
}

// images answers DescribeImages: by ImageId, by Owner (+ name filters),
// or ExecutableBy=self (shared, not public).
func (m *Server) images(region string, form url.Values) string {
	ids := values(form, "ImageId.")
	owners := values(form, "Owner.")
	execBy := values(form, "ExecutableBy.")
	names, _ := filter(form, "name")
	var b strings.Builder
	for _, im := range images() {
		switch {
		case len(ids) > 0:
			if !contains(ids, im.id) {
				continue
			}
		case contains(execBy, "self"):
			if im.owner != "shared" {
				continue
			}
		case len(owners) > 0:
			if !contains(owners, im.owner) {
				continue
			}
			if len(names) > 0 {
				ok := false
				for _, n := range names {
					if matchGlob(n, im.name) {
						ok = true
					}
				}
				if !ok {
					continue
				}
			}
		default:
			continue
		}
		// eu-central-1 has a smaller image set: no own images.
		if region == "eu-central-1" && (im.owner == "self" || im.owner == "shared") {
			continue
		}
		pd, plat := "Linux/UNIX", ""
		if im.platform == "windows" {
			pd, plat = "Windows", "<platform>windows</platform>"
		}
		ownerID, alias, public := im.owner, "", "true"
		switch im.owner {
		case "amazon":
			ownerID, alias = AmazonOwnerID, "<imageOwnerAlias>amazon</imageOwnerAlias>"
		case "self":
			ownerID, public = Account, "false"
		case "shared":
			ownerID, public = OtherAccount, "false"
		case "marketplace":
			ownerID, alias = "679593333241", "<imageOwnerAlias>aws-marketplace</imageOwnerAlias>"
		}
		extra := ""
		if im.tagged {
			extra += `<tagSet><item><key>` + ImageTag + `</key><value>1.2.0</value></item></tagSet>`
		}
		if im.product != "" {
			extra += `<productCodes><item><productCode>` + im.product + `</productCode><type>marketplace</type></item></productCodes>`
		}
		fmt.Fprintf(&b, `<item><imageId>%s</imageId><imageState>available</imageState><imageOwnerId>%s</imageOwnerId>%s<isPublic>%s</isPublic><name>%s</name><creationDate>%s</creationDate><architecture>%s</architecture>%s<platformDetails>%s</platformDetails><rootDeviceName>%s</rootDeviceName><blockDeviceMapping><item><deviceName>%s</deviceName><ebs><volumeSize>%d</volumeSize></ebs></item></blockDeviceMapping>%s</item>`,
			im.id, ownerID, alias, public, html.EscapeString(im.name), im.created, im.arch, plat, pd, im.root, im.root, im.size, extra)
	}
	return b.String()
}

// matchGlob matches AWS name filters (only '*' wildcards).
func matchGlob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for i, part := range parts[1:] {
		if i == len(parts)-2 {
			return strings.HasSuffix(s, part)
		}
		j := strings.Index(s, part)
		if j < 0 {
			return false
		}
		s = s[j+len(part):]
	}
	return s == ""
}

func (m *Server) page(items []string, token string) (string, string) {
	return m.pageN(items, token, "")
}

// pageN pages items by MaxResults (capped at the mock's page size unless
// bulk types are on, where AWS's 100 applies).
func (m *Server) pageN(items []string, token, maxResults string) (string, string) {
	size := m.PageSize
	if n, err := strconv.Atoi(maxResults); err == nil && n > 0 && m.BulkTypes > 0 {
		size = min(n, 100)
	}
	start, _ := strconv.Atoi(token)
	if start > len(items) {
		start = len(items)
	}
	end := min(start+size, len(items))
	next := ""
	if end < len(items) {
		next = "<nextToken>" + strconv.Itoa(end) + "</nextToken>"
	}
	return strings.Join(items[start:end], ""), next
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func containsInt(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func instXML(i Inst) string {
	reason := ""
	if i.Reason != "" {
		reason = "<stateReason><code>" + i.Reason + "</code></stateReason>"
	}
	extra := ""
	if i.PublicIP != "" {
		extra += "<ipAddress>" + i.PublicIP + "</ipAddress>"
	}
	if i.Platform != "" {
		extra += "<platform>" + i.Platform + "</platform>"
	}
	if i.VPC != "" {
		// Card D5: the VPC and the primary interface with its groups
		// and the owner of its public address.
		extra += "<vpcId>" + i.VPC + "</vpcId><networkInterfaceSet><item><networkInterfaceId>" + ENIOf(i.ID) +
			"</networkInterfaceId><attachment><deviceIndex>0</deviceIndex></attachment><groupSet>"
		for _, g := range i.Groups {
			extra += "<item><groupId>" + g + "</groupId></item>"
		}
		extra += "</groupSet>"
		if i.PublicIP != "" {
			owner := "amazon"
			if i.ElasticIP {
				owner = Account
			}
			extra += "<association><publicIp>" + i.PublicIP + "</publicIp><ipOwnerId>" + owner + "</ipOwnerId></association>"
		}
		extra += "</item></networkInterfaceSet>"
	}
	return fmt.Sprintf(`<item><instanceId>%s</instanceId><instanceState><name>%s</name></instanceState>%s<privateIpAddress>10.0.1.%d</privateIpAddress>%s<clientToken>%s</clientToken></item>`,
		i.ID, i.State, reason, len(i.ID)%200+1, extra, html.EscapeString(i.Token))
}

// ENIOf is the primary network interface ID of instance id.
func ENIOf(id string) string { return "eni-" + strings.TrimPrefix(id, "i-") }

// SetConsole sets what GetConsoleOutput returns for id.
func (m *Server) SetConsole(id, text string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if inst, ok := m.Insts[id]; ok {
		inst.Console = text
	}
}

func sortedPorts(r map[int][]string) []int {
	var out []int
	for p, srcs := range r {
		if len(srcs) > 0 {
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

// run implements RunInstances with ClientToken idempotency.
func (m *Server) run(region string, form url.Values) (code, msg string, ok bool) {
	for _, req := range []string{"ImageId", "InstanceType", "MinCount", "MaxCount", "NetworkInterface.1.SubnetId", "NetworkInterface.1.SecurityGroupId.1", "ClientToken", "UserData"} {
		if form.Get(req) == "" {
			return "MissingParameter", "missing " + req, false
		}
	}
	if form.Get("SubnetId") != "" || form.Get("SecurityGroupId.1") != "" {
		return "InvalidParameterCombination", "Network interfaces and an instance-level subnet or security groups may not be specified on the same request", false
	}
	m.Mu.Lock()
	var sub *subnet
	for i, s := range m.subnets[region] {
		if s.id == form.Get("NetworkInterface.1.SubnetId") {
			sub = &m.subnets[region][i]
		}
	}
	var groupErr string
	for _, g := range values(form, "NetworkInterface.1.SecurityGroupId.") {
		if grp := m.Groups[g]; grp == nil || sub == nil || grp.VPC != sub.vpc {
			groupErr = g
		}
	}
	subscribed := m.Subscribed
	m.Mu.Unlock()
	switch {
	case sub == nil:
		return "InvalidSubnetID.NotFound", "subnet not found", false
	case groupErr != "":
		return "InvalidGroup.NotFound", "security group " + groupErr + " not in the subnet's VPC", false
	}
	for _, im := range images() {
		if im.id == form.Get("ImageId") && im.product != "" && !subscribed[im.product] {
			return "OptInRequired", "In order to use this AWS Marketplace product you need to accept terms and subscribe.", false
		}
	}
	ud, err := base64.StdEncoding.DecodeString(form.Get("UserData"))
	if err != nil {
		return "InvalidUserData.Malformed", "user data is not base64", false
	}
	token := form.Get("ClientToken")
	m.Mu.Lock()
	m.Runs = append(m.Runs, form)
	if id, dup := m.ByToken[token]; dup {
		same := m.Insts[id].UserData == string(ud) && m.Insts[id].Params.Get("ImageId") == form.Get("ImageId")
		m.Mu.Unlock()
		if !same {
			return "IdempotentParameterMismatch", "token reused with different parameters", false
		}
		return "", "", true
	}
	m.Serial++
	inst := &Inst{ID: fmt.Sprintf("i-0%016x", m.Serial), Region: region, State: "pending", Token: token, Params: form, UserData: string(ud),
		VPC: sub.vpc, Groups: values(form, "NetworkInterface.1.SecurityGroupId.")}
	if (sub.mapPublic && form.Get("NetworkInterface.1.AssociatePublicIpAddress") != "false") || form.Get("NetworkInterface.1.AssociatePublicIpAddress") == "true" {
		inst.PublicIP = fmt.Sprintf("203.0.113.%d", m.Serial%250+1)
		if m.PublicIPFor != nil {
			inst.PublicIP = m.PublicIPFor(m.Serial)
		}
	}
	for _, im := range images() {
		if im.id == form.Get("ImageId") && im.platform == "windows" {
			inst.Platform = "windows"
		}
	}
	m.Insts[inst.ID] = inst
	m.Order = append(m.Order, inst.ID)
	m.ByToken[token] = inst.ID
	onRun := m.OnRun
	cp := *inst
	m.Mu.Unlock()
	if onRun != nil {
		go onRun(cp)
	}
	return "", "", true
}

func (m *Server) ssmCall(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("X-Amz-Target") != "AmazonSSM.GetParameters" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		jsonErr(w, 400, "InvalidParameterException", "bad target")
		return
	}
	m.Mu.Lock()
	m.Calls["GetParameters"]++
	denied := m.Denied["GetParameters"]
	m.Mu.Unlock()
	if denied {
		jsonErr(w, 400, "AccessDeniedException", "User is not authorized to perform: ssm:GetParameters")
		return
	}
	var req struct{ Names []string }
	if json.Unmarshal(body, &req) != nil || len(req.Names) == 0 || len(req.Names) > 10 {
		jsonErr(w, 400, "ValidationException", "1-10 names")
		return
	}
	type param struct{ Name, Type, Value string }
	out := struct {
		Parameters        []param
		InvalidParameters []string
	}{Parameters: []param{}, InvalidParameters: []string{}}
	m.Mu.Lock()
	for _, n := range req.Names {
		if v, ok := m.SSM[n]; ok {
			out.Parameters = append(out.Parameters, param{n, "String", v})
		} else {
			out.InvalidParameters = append(out.InvalidParameters, n)
		}
	}
	m.Mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(out)
}

// Price List API request and response (only what the mock reads).
type priceRequest struct {
	ServiceCode string `json:"ServiceCode"`
	Filters     []struct {
		Type  string `json:"Type"`
		Field string `json:"Field"`
		Value string `json:"Value"`
	} `json:"Filters"`
	FormatVersion string `json:"FormatVersion"`
	MaxResults    int    `json:"MaxResults,omitempty"`
	NextToken     string `json:"NextToken,omitempty"`
}

type priceResponse struct {
	PriceList []string `json:"PriceList"`
	NextToken string   `json:"NextToken"`
}

func (m *Server) pricing(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("X-Amz-Target") != "AWSPriceListService.GetProducts" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		jsonErr(w, 400, "InvalidParameterException", "bad target")
		return
	}
	m.Mu.Lock()
	m.Calls["GetProducts"]++
	denied := m.Denied["GetProducts"]
	delay := m.PriceDelay
	bulk, pageSize := m.BulkTypes, m.PageSize
	m.Mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if denied {
		jsonErr(w, 400, "AccessDeniedException", "User is not authorized to perform: pricing:GetProducts")
		return
	}
	var req priceRequest
	if json.Unmarshal(body, &req) != nil || req.ServiceCode != "AmazonEC2" || req.FormatVersion != "aws_v1" {
		jsonErr(w, 400, "InvalidParameterException", "bad request")
		return
	}
	f := map[string]string{}
	for _, x := range req.Filters {
		if x.Type != "TERM_MATCH" {
			jsonErr(w, 400, "InvalidParameterException", "bad filter type")
			return
		}
		f[x.Field] = x.Value
	}
	pr, ok := prices[f["regionCode"]]
	var items []string
	item := func(attrs map[string]string, unit, usd string) string {
		doc := map[string]any{
			"product": map[string]any{"productFamily": f["productFamily"], "attributes": attrs},
			"terms": map[string]any{"OnDemand": map[string]any{"SKU.JRTCKXETXF": map[string]any{
				"priceDimensions": map[string]any{"SKU.JRTCKXETXF.6YS6EN2CT7": map[string]any{
					"unit": unit, "pricePerUnit": map[string]string{"USD": usd}}}}}},
		}
		b, _ := json.Marshal(doc)
		return string(b)
	}
	if ok {
		switch f["productFamily"] {
		case "Compute Instance":
			wantOS := map[string]string{"RunInstances": "Linux", "RunInstances:0002": "Windows"}[f["operation"]]
			if f["tenancy"] != "Shared" || f["capacitystatus"] != "Used" || f["marketoption"] != "OnDemand" || f["preInstalledSw"] != "NA" ||
				wantOS == "" || f["operatingSystem"] != wantOS {
				break
			}
			src := map[string]string{}
			for t, v := range map[string]map[string]string{"RunInstances": pr.linux, "RunInstances:0002": pr.windows}[f["operation"]] {
				src[t] = v
			}
			if f["regionCode"] == "us-east-1" {
				for i := range bulk {
					src[fmt.Sprintf("bulk%d.xlarge", i)] = "0.2000000000"
				}
			}
			var types []string
			for t := range src {
				types = append(types, t)
			}
			sort.Strings(types)
			for _, t := range types {
				items = append(items, item(map[string]string{"instanceType": t, "regionCode": f["regionCode"]}, "Hrs", src[t]))
			}
			// An unrelated type the catalog must ignore.
			items = append(items, item(map[string]string{"instanceType": "x2iedn.32xlarge", "regionCode": f["regionCode"]}, "Hrs", "26.6800000000"))
		case "Storage":
			if f["volumeApiName"] == "gp3" {
				items = append(items, item(map[string]string{"volumeApiName": "gp3"}, "GB-Mo", pr.gp3))
			}
		default:
			items = append(items, item(map[string]string{}, "Hrs", "1.0"))
		}
	}
	size := pageSize
	if bulk > 0 {
		size = 100
	}
	if req.MaxResults > 0 && req.MaxResults < size {
		size = req.MaxResults
	}
	start, _ := strconv.Atoi(req.NextToken)
	start = min(start, len(items))
	end := min(start+size, len(items))
	out := priceResponse{PriceList: items[start:end]}
	if end < len(items) {
		out.NextToken = strconv.Itoa(end)
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(out)
}
