package aws

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockAWS is an in-process stand-in for the EC2, STS and Price List APIs:
// it checks request signatures, keeps instances in memory, honours
// ClientToken idempotency, and injects throttling, lost responses,
// eventual consistency and denied permissions. Nothing reaches AWS.
const (
	mockAccessKey = "AKIAMOCKMOCKMOCK0001"
	mockSecret    = "mock-secret-access-key-do-not-use-0001"
	mockAccount   = "123456789012"
)

type mockInst struct {
	ID, Region, State, Token, Reason string
	Params                           url.Values
	UserData                         string
}

type mockFail struct {
	status int
	code   string
}

type mockAWS struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	insts     map[string]*mockInst
	order     []string
	byToken   map[string]string
	serial    int
	calls     map[string]int
	fail      map[string][]mockFail // queued failures per action
	lose      map[string]int        // process, then answer 500
	denied    map[string]bool       // action -> UnauthorizedOperation / AccessDenied
	hide      int                   // DescribeInstances by ID misses new instances this many times
	onRun     func(inst mockInst)
	pageSize  int
	sigErrors int
}

func newMock(t *testing.T) *mockAWS {
	m := &mockAWS{t: t, insts: map[string]*mockInst{}, byToken: map[string]string{}, calls: map[string]int{},
		fail: map[string][]mockFail{}, lose: map[string]int{}, denied: map[string]bool{}, pageSize: 2}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockAWS) endpoint(service, region string) string {
	return m.srv.URL + "/" + service + "/" + region + "/"
}

// provider returns an adapter wired to the mock with fast retries.
func (m *mockAWS) provider() *Provider {
	return New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, HTTPClient: m.srv.Client()})
}

func (m *mockAWS) count(action string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[action]
}

func (m *mockAWS) instances() []mockInst {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []mockInst
	for _, id := range m.order {
		out = append(out, *m.insts[id])
	}
	return out
}

func (m *mockAWS) setState(id, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.insts[id].State = state
}

func (m *mockAWS) set(fn func(m *mockAWS)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(m)
}

func (m *mockAWS) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	service, region := parts[0], parts[1]
	body, _ := io.ReadAll(r.Body)
	if !m.checkSignature(r, body, service, region) {
		m.mu.Lock()
		m.sigErrors++
		m.mu.Unlock()
		if service == "pricing" {
			jsonErr(w, 403, "UnrecognizedClientException", "The security token included in the request is invalid.")
			return
		}
		xmlErr(w, service, 401, "AuthFailure", "AWS was not able to validate the provided access credentials")
		return
	}
	switch service {
	case "pricing":
		m.pricing(w, r, body)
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
func (m *mockAWS) checkSignature(r *http.Request, body []byte, service, region string) bool {
	auth := r.Header.Get("Authorization")
	date, err := time.Parse(amzDate, r.Header.Get("X-Amz-Date"))
	if err != nil || !strings.Contains(auth, "Credential="+mockAccessKey+"/"+date.Format("20060102")+"/"+region+"/"+service+"/aws4_request") {
		return false
	}
	c, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for k, v := range r.Header {
		if k != "Authorization" {
			c.Header[k] = v
		}
	}
	sign(c, body, keys{AccessKeyID: mockAccessKey, SecretAccessKey: mockSecret}, region, service, date)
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
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws.pricing#" + code, "message": msg})
}

// injected pops a queued failure for action.
func (m *mockAWS) injected(action string) *mockFail {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[action]++
	if q := m.fail[action]; len(q) > 0 {
		m.fail[action] = q[1:]
		return &q[0]
	}
	return nil
}

var mockRegions = []string{"eu-central-1", "us-east-1", "us-west-2"}

type mockImage struct {
	id, name, owner, arch, platform, created, root string
	size                                           int
	region                                         string
	tagged                                         bool
}

var mockImages = []mockImage{
	{amiOld, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20240101", ownerCanonical, "x86_64", "", "2024-01-01T00:00:00.000Z", "/dev/sda1", 8, "us-east-1", false},
	{amiUbuntu, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20240601", ownerCanonical, "x86_64", "", "2024-06-01T00:00:00.000Z", "/dev/sda1", 8, "us-east-1", false},
	{amiArm, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-arm64-server-20240601", ownerCanonical, "arm64", "", "2024-06-01T00:00:00.000Z", "/dev/sda1", 8, "us-east-1", false},
	{amiWindows, "Windows_Server-2022-English-Full-Base-2024.06.12", ownerAmazon, "x86_64", "windows", "2024-06-12T00:00:00.000Z", "/dev/sda1", 30, "us-east-1", false},
	{amiSelf, "meridian-node-1.2.0", "self", "x86_64", "", "2024-07-01T00:00:00.000Z", "/dev/xvda", 20, "us-east-1", true},
	{amiFRA, "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20240601", ownerCanonical, "x86_64", "", "2024-06-01T00:00:00.000Z", "/dev/sda1", 8, "eu-central-1", false},
}

const (
	amiOld     = "ami-0aaa00000000000a1"
	amiUbuntu  = "ami-0aaa00000000000a2"
	amiArm     = "ami-0bbb00000000000b1"
	amiWindows = "ami-0ccc00000000000c1"
	amiSelf    = "ami-0ddd00000000000d1"
	amiFRA     = "ami-0eee00000000000e1"
	subnetUSE  = "subnet-0a10000001"
)

var mockTypes = map[string]struct {
	vcpu, mem int
	arch      string
}{"t3.medium": {2, 4096, "x86_64"}, "t4g.medium": {2, 4096, "arm64"}, "m7i.large": {2, 8192, "x86_64"}}

var mockOffered = map[string][]string{
	"us-east-1": {"t3.medium", "t4g.medium", "m7i.large"}, "eu-central-1": {"t3.medium", "m7i.large"}, "us-west-2": {"t3.medium"},
}

// Hourly USD list prices: linux, windows; gp3 per GB-month.
var mockPrices = map[string]struct {
	linux, windows map[string]string
	gp3            string
}{
	"us-east-1": {map[string]string{"t3.medium": "0.0416000000", "t4g.medium": "0.0336000000", "m7i.large": "0.1008000000"},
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

func (m *mockAWS) query(w http.ResponseWriter, service, region string, form url.Values) {
	action := form.Get("Action")
	want := map[string]string{"sts": stsVersion, "ec2": ec2Version}[service]
	if form.Get("Version") != want {
		xmlErr(w, service, 400, "InvalidAction", "bad version")
		return
	}
	if f := m.injected(action); f != nil {
		xmlErr(w, service, f.status, f.code, "injected failure")
		return
	}
	m.mu.Lock()
	denied := m.denied[action]
	m.mu.Unlock()
	if denied {
		xmlErr(w, service, 403, "UnauthorizedOperation", "You are not authorized to perform this operation. Encoded authorization failure message: xyz")
		return
	}
	if form.Get("DryRun") == "true" {
		xmlErr(w, service, 412, "DryRunOperation", "Request would have succeeded, but DryRun flag is set.")
		return
	}
	var b strings.Builder
	w.Header().Set("Content-Type", "text/xml")
	switch action {
	case "GetCallerIdentity":
		fmt.Fprintf(&b, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::%s:user/meridian</Arn><UserId>AIDA</UserId><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, mockAccount, mockAccount)
	case "DescribeRegions":
		b.WriteString(`<DescribeRegionsResponse><regionInfo>`)
		for _, r := range mockRegions {
			fmt.Fprintf(&b, `<item><regionName>%s</regionName><regionEndpoint>ec2.%s.amazonaws.com</regionEndpoint></item>`, r, r)
		}
		b.WriteString(`</regionInfo></DescribeRegionsResponse>`)
	case "DescribeImages":
		ids := values(form, "ImageId.")
		owners := values(form, "Owner.")
		names, _ := filter(form, "name")
		tagKeys, _ := filter(form, "tag-key")
		b.WriteString(`<DescribeImagesResponse><imagesSet>`)
		for _, im := range mockImages {
			if im.region != region {
				continue
			}
			switch {
			case len(ids) > 0:
				if !contains(ids, im.id) {
					continue
				}
			case contains(owners, "self"):
				if im.owner != "self" || (len(tagKeys) > 0 && !im.tagged) {
					continue
				}
			default:
				if !contains(owners, im.owner) {
					continue
				}
				ok := false
				for _, n := range names {
					if g, _ := matchGlob(n, im.name); g {
						ok = true
					}
				}
				if !ok {
					continue
				}
			}
			pd := "Linux/UNIX"
			plat := ""
			if im.platform == "windows" {
				pd, plat = "Windows", "<platform>windows</platform>"
			}
			fmt.Fprintf(&b, `<item><imageId>%s</imageId><imageState>available</imageState><name>%s</name><creationDate>%s</creationDate><architecture>%s</architecture>%s<platformDetails>%s</platformDetails><rootDeviceName>%s</rootDeviceName><blockDeviceMapping><item><deviceName>%s</deviceName><ebs><volumeSize>%d</volumeSize></ebs></item></blockDeviceMapping></item>`,
				im.id, im.name, im.created, im.arch, plat, pd, im.root, im.root, im.size)
		}
		b.WriteString(`</imagesSet></DescribeImagesResponse>`)
	case "DescribeInstanceTypes":
		b.WriteString(`<DescribeInstanceTypesResponse><instanceTypeSet>`)
		for _, t := range values(form, "InstanceType.") {
			if info, ok := mockTypes[t]; ok {
				fmt.Fprintf(&b, `<item><instanceType>%s</instanceType><vCpuInfo><defaultVCpus>%d</defaultVCpus></vCpuInfo><memoryInfo><sizeInMiB>%d</sizeInMiB></memoryInfo><processorInfo><supportedArchitectures><item>%s</item></supportedArchitectures></processorInfo></item>`, t, info.vcpu, info.mem, info.arch)
			}
		}
		b.WriteString(`</instanceTypeSet></DescribeInstanceTypesResponse>`)
	case "DescribeInstanceTypeOfferings":
		want, _ := filter(form, "instance-type")
		var items []string
		for _, t := range mockOffered[region] {
			if contains(want, t) {
				items = append(items, `<item><instanceType>`+t+`</instanceType><locationType>region</locationType></item>`)
			}
		}
		page, next := m.page(items, form.Get("NextToken"))
		fmt.Fprintf(&b, `<DescribeInstanceTypeOfferingsResponse><instanceTypeOfferingSet>%s</instanceTypeOfferingSet>%s</DescribeInstanceTypeOfferingsResponse>`, page, next)
	case "DescribeSubnets":
		items := []string{
			fmt.Sprintf(`<item><subnetId>subnet-0%s0000001</subnetId><vpcId>vpc-01</vpcId><availabilityZone>%sa</availabilityZone><cidrBlock>10.0.1.0/24</cidrBlock><state>available</state><tagSet><item><key>Name</key><value>edge-a</value></item></tagSet></item>`, hexRegion(region), region),
			fmt.Sprintf(`<item><subnetId>subnet-0%s0000002</subnetId><vpcId>vpc-01</vpcId><availabilityZone>%sb</availabilityZone><cidrBlock>10.0.2.0/24</cidrBlock><state>available</state></item>`, hexRegion(region), region),
		}
		page, next := m.page(items, form.Get("NextToken"))
		fmt.Fprintf(&b, `<DescribeSubnetsResponse><subnetSet>%s</subnetSet>%s</DescribeSubnetsResponse>`, page, next)
	case "RunInstances":
		if code, msg, ok := m.run(region, form); !ok {
			status := 400
			if code == "InternalError" {
				status = 500
			}
			xmlErr(w, service, status, code, msg)
			return
		} else {
			m.mu.Lock()
			inst := *m.insts[m.byToken[form.Get("ClientToken")]]
			m.mu.Unlock()
			fmt.Fprintf(&b, `<RunInstancesResponse><reservationId>r-1</reservationId><instancesSet>%s</instancesSet></RunInstancesResponse>`, instXML(inst))
		}
	case "DescribeInstances":
		ids := values(form, "InstanceId.")
		tokens, byToken := filter(form, "client-token")
		m.mu.Lock()
		var items []string
		missing := false
		for _, id := range ids {
			inst, ok := m.insts[id]
			if !ok || inst.Region != region {
				missing = true
				continue
			}
			if m.hide > 0 {
				m.hide--
				missing = true
				continue
			}
			items = append(items, instXML(*inst))
		}
		if byToken {
			for _, id := range m.order {
				if inst := m.insts[id]; inst.Region == region && contains(tokens, inst.Token) {
					items = append(items, instXML(*inst))
				}
			}
		}
		m.mu.Unlock()
		if missing {
			xmlErr(w, service, 400, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		fmt.Fprintf(&b, `<DescribeInstancesResponse><reservationSet><item><reservationId>r-1</reservationId><instancesSet>%s</instancesSet></item></reservationSet></DescribeInstancesResponse>`, strings.Join(items, ""))
	case "TerminateInstances":
		id := form.Get("InstanceId.1")
		m.mu.Lock()
		inst, ok := m.insts[id]
		if ok && inst.Region == region {
			inst.State = "terminated"
		}
		m.mu.Unlock()
		if !ok {
			xmlErr(w, service, 400, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		fmt.Fprintf(&b, `<TerminateInstancesResponse><instancesSet><item><instanceId>%s</instanceId><currentState><name>shutting-down</name></currentState></item></instancesSet></TerminateInstancesResponse>`, id)
	default:
		xmlErr(w, service, 400, "InvalidAction", "unknown action "+action)
		return
	}
	m.mu.Lock()
	lose := m.lose[action] > 0
	if lose {
		m.lose[action]--
	}
	m.mu.Unlock()
	if lose {
		xmlErr(w, service, 500, "InternalError", "response lost after processing")
		return
	}
	_, _ = io.WriteString(w, b.String())
}

func hexRegion(r string) string {
	return map[string]string{"us-east-1": "a1", "eu-central-1": "b2", "us-west-2": "c3"}[r]
}

func (m *mockAWS) page(items []string, token string) (string, string) {
	start, _ := strconv.Atoi(token)
	end := min(start+m.pageSize, len(items))
	if start > len(items) {
		start = len(items)
	}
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

func instXML(i mockInst) string {
	reason := ""
	if i.Reason != "" {
		reason = "<stateReason><code>" + i.Reason + "</code></stateReason>"
	}
	return fmt.Sprintf(`<item><instanceId>%s</instanceId><instanceState><name>%s</name></instanceState>%s<privateIpAddress>10.0.1.%d</privateIpAddress><clientToken>%s</clientToken></item>`,
		i.ID, i.State, reason, len(i.ID)%200+1, html.EscapeString(i.Token))
}

// run implements RunInstances with ClientToken idempotency.
func (m *mockAWS) run(region string, form url.Values) (code, msg string, ok bool) {
	for _, req := range []string{"ImageId", "InstanceType", "MinCount", "MaxCount", "SubnetId", "ClientToken", "UserData"} {
		if form.Get(req) == "" {
			return "MissingParameter", "missing " + req, false
		}
	}
	ud, err := base64.StdEncoding.DecodeString(form.Get("UserData"))
	if err != nil {
		return "InvalidUserData.Malformed", "user data is not base64", false
	}
	token := form.Get("ClientToken")
	m.mu.Lock()
	if id, dup := m.byToken[token]; dup {
		same := m.insts[id].UserData == string(ud) && m.insts[id].Params.Get("ImageId") == form.Get("ImageId")
		m.mu.Unlock()
		if !same {
			return "IdempotentParameterMismatch", "token reused with different parameters", false
		}
		return "", "", true
	}
	m.serial++
	inst := &mockInst{ID: fmt.Sprintf("i-0%016x", m.serial), Region: region, State: "pending", Token: token, Params: form, UserData: string(ud)}
	m.insts[inst.ID] = inst
	m.order = append(m.order, inst.ID)
	m.byToken[token] = inst.ID
	onRun := m.onRun
	cp := *inst
	m.mu.Unlock()
	if onRun != nil {
		go onRun(cp)
	}
	return "", "", true
}

func (m *mockAWS) pricing(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("X-Amz-Target") != "AWSPriceListService.GetProducts" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		jsonErr(w, 400, "InvalidParameterException", "bad target")
		return
	}
	m.mu.Lock()
	m.calls["GetProducts"]++
	denied := m.denied["GetProducts"]
	m.mu.Unlock()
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
	pr, ok := mockPrices[f["regionCode"]]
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
			if f["tenancy"] != "Shared" || f["capacitystatus"] != "Used" || f["marketoption"] != "OnDemand" {
				break
			}
			src := map[string]map[string]string{"RunInstances": pr.linux, "RunInstances:0002": pr.windows}[f["operation"]]
			var types []string
			for t := range src {
				types = append(types, t)
			}
			sort.Strings(types)
			for _, t := range types {
				items = append(items, item(map[string]string{"instanceType": t, "regionCode": f["regionCode"]}, "Hrs", src[t]))
			}
			// An unrelated type the catalog must ignore.
			items = append(items, item(map[string]string{"instanceType": "x2iedn.32xlarge"}, "Hrs", "26.6800000000"))
		case "Storage":
			if f["volumeApiName"] == "gp3" {
				items = append(items, item(map[string]string{"volumeApiName": "gp3"}, "GB-Mo", pr.gp3))
			}
		default:
			items = append(items, item(map[string]string{}, "Hrs", "1.0"))
		}
	}
	size := m.pageSize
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
