package v1

import (
	"testing"
	"time"
)

func sampleCustomer() *Customer {
	return &Customer{Schema: SchemaCustomer, ID: fixedID(PrefixCustomer, 7), Name: "My Site", Email: "ops@mysite.com",
		Domains: []string{"mysite.com", "mysite-cdn.net"}, ShareIDs: []string{fixedID(PrefixShare, 4)},
		Quota:     CustomerQuota{Requests: 2_000_000, Bytes: 250_000_000_000, Action: QuotaSuspend},
		Suspended: true, SuspendReason: "invoice overdue", Revision: 3}
}

func sampleCustomerUsage() *CustomerUsage {
	at := time.Date(2026, 12, 14, 8, 30, 0, 0, time.UTC)
	return &CustomerUsage{Schema: SchemaCustomerUsage, CustomerID: fixedID(PrefixCustomer, 7), Period: "2026-12",
		Start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Requests: 2_000_001, Bytes: 9_000_000, ExceededAt: &at,
		Services: []ServiceUsage{{ServiceID: fixedID(PrefixService, 5), Requests: 2_000_001, Bytes: 9_000_000}}}
}

func TestCustomerGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"customer.json", SchemaCustomer, sampleCustomer(), func() any { return &Customer{} }},
		{"customer_usage.json", SchemaCustomerUsage, sampleCustomerUsage(), func() any { return &CustomerUsage{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestCustomerValidation(t *testing.T) {
	if err := sampleCustomer().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]struct {
		mod   func(c *Customer)
		field string
	}{
		"no name":         {func(c *Customer) { c.Name = " " }, "name"},
		"bad email":       {func(c *Customer) { c.Email = "ops" }, "email"},
		"upper domain":    {func(c *Customer) { c.Domains = []string{"MySite.com"} }, "domains[0]"},
		"tld claim":       {func(c *Customer) { c.Domains = []string{"com"} }, "domains[0]"},
		"overlap":         {func(c *Customer) { c.Domains = []string{"mysite.com", "cdn.mysite.com"} }, "domains[1]"},
		"bad share":       {func(c *Customer) { c.ShareIDs = []string{"svc_x"} }, "share_ids[0]"},
		"dup share":       {func(c *Customer) { c.ShareIDs = []string{fixedID(PrefixShare, 4), fixedID(PrefixShare, 4)} }, "share_ids[1]"},
		"action":          {func(c *Customer) { c.Quota.Action = "throttle" }, "quota.action"},
		"requests":        {func(c *Customer) { c.Quota.Requests = MaxQuotaRequests + 1 }, "quota.requests"},
		"reason resumed":  {func(c *Customer) { c.Suspended = false }, "suspend_reason"},
		"revision":        {func(c *Customer) { c.Revision = 0 }, "revision"},
		"wrong id prefix": {func(c *Customer) { c.ID = fixedID(PrefixUser, 1) }, "id"},
	}
	for name, c := range bad {
		cu := sampleCustomer()
		c.mod(cu)
		err := cu.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: %v (want field %s)", name, err, c.field)
		}
	}
}

func TestCustomerRequestNormalizes(t *testing.T) {
	r := CustomerRequest{Schema: SchemaCustomerRequest, Name: " Example ", Email: "ops@example.com",
		Domains: []string{"Example.COM."}}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	cur := sampleCustomer()
	c := r.Customer(cur.ID, 4, cur)
	if c.Name != "Example" || c.Domains[0] != "example.com" || c.Quota.Action != QuotaAdvisory || !c.Suspended ||
		c.SuspendReason != cur.SuspendReason || c.ShareIDs == nil || c.Validate() != nil {
		t.Fatalf("normalized: %+v", c)
	}
	if err := (&CustomerSuspension{Schema: SchemaCustomerSuspension, Reason: "x"}).Validate(); err == nil {
		t.Fatal("resume with reason accepted")
	}
}

func TestDomainCoverage(t *testing.T) {
	for _, c := range []struct {
		claim, d string
		want     bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "cdn.example.com", true},
		{"example.com", "badexample.com", false},
		{"cdn.example.com", "example.com", false},
	} {
		if DomainCovers(c.claim, c.d) != c.want {
			t.Errorf("DomainCovers(%q, %q) != %v", c.claim, c.d, c.want)
		}
	}
	if !DomainsOverlap("cdn.example.com", "example.com") || DomainsOverlap("a.example.com", "b.example.com") {
		t.Fatal("DomainsOverlap")
	}
}

func TestUsagePeriodAndQuota(t *testing.T) {
	p, start, end := UsagePeriod(time.Date(2026, 12, 31, 23, 59, 0, 0, time.FixedZone("x", -3600)))
	if p != "2027-01" || !start.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("period %s %v %v", p, start, end)
	}
	if _, _, err := ParseUsagePeriod("2026-13"); err == nil {
		t.Fatal("bad period accepted")
	}
	if s, _, err := ParseUsagePeriod("2026-02"); err != nil || s.Month() != time.February {
		t.Fatalf("parse: %v %v", s, err)
	}
	q := CustomerQuota{Requests: 10, Action: QuotaSuspend}
	if q.Exceeded(10, 1<<40) || !q.Exceeded(11, 0) || (CustomerQuota{}).Exceeded(1<<60, 1<<60) {
		t.Fatal("Exceeded")
	}
}

func TestHeartbeatUsage(t *testing.T) {
	hb := sampleHeartbeat()
	hb.Usage = []ServiceUsage{{ServiceID: fixedID(PrefixService, 1), Requests: 3, Bytes: 9}}
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	hb.Usage = append(hb.Usage, hb.Usage[0])
	if err := hb.Validate(); err == nil || err.(*Error).Field != "usage[1].service_id" {
		t.Fatalf("duplicate usage: %v", err)
	}
	ns := NodeService{Suspended: "nope"}
	if err := ns.validate(); err == nil || err.(*Error).Field != "suspended" {
		t.Fatalf("bad suspension: %v", err)
	}
}
