package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Customers (card 19). A customer (meridian.customer/v1, resource
// "customer") owns services and the domains it claims, is linked to the
// shares it may publish, and has usage quotas per calendar month (UTC).
//
//   - Domain claims: a claim "example.com" covers example.com and every
//     subdomain. Claims never overlap between customers. A service using a
//     claimed domain must be owned by the claiming customer; an owned
//     service may only use domains its customer claims.
//   - Share links: an owned service may publish only shares linked to its
//     customer. A link grants publication rights only; replication and
//     membership stay independent. Shares may be linked to several
//     customers (shared infrastructure).
//   - Suspension: a suspended customer (by an operator, or automatically
//     when a quota with action "suspend" is exceeded) has every owned
//     service delivered to edges with NodeService.Suspended set; edges
//     refuse its requests. A partitioned edge stops serving at the latest
//     after the service's policy_ttl_seconds without controller contact.
//   - Metering: edges count requests and response body bytes per service
//     and report cumulative counters per agent boot in heartbeats
//     (Heartbeat.Usage); the controller adds the differences to the
//     owning customer's monthly usage.

// Customer limits.
const (
	MaxCustomerDomains = 256
	MaxCustomerShares  = 256
	MaxQuotaRequests   = 1_000_000_000_000_000 // per month
	MaxQuotaBytes      = 1 << 62               // per month
	// MaxUsageReports bounds Heartbeat.Usage entries.
	MaxUsageReports = 4096
)

// QuotaAction is what happens when a customer exceeds a quota.
type QuotaAction string

const (
	// QuotaAdvisory records the overage (audit event, usage flag) and keeps
	// serving.
	QuotaAdvisory QuotaAction = "advisory"
	// QuotaSuspend suspends the customer's services until the next period
	// or until the quota is raised or the action changed.
	QuotaSuspend QuotaAction = "suspend"
)

// Valid reports whether a is a known action.
func (a QuotaAction) Valid() bool { return a == QuotaAdvisory || a == QuotaSuspend }

// CustomerQuota limits monthly usage; 0 means unlimited.
type CustomerQuota struct {
	Requests uint64      `json:"requests"`
	Bytes    uint64      `json:"bytes"`
	Action   QuotaAction `json:"action"`
}

// Exceeded reports whether usage is over q.
func (q CustomerQuota) Exceeded(requests, bytes uint64) bool {
	return (q.Requests > 0 && requests > q.Requests) || (q.Bytes > 0 && bytes > q.Bytes)
}

// SuspensionReason says why a service is not delivered.
type SuspensionReason string

const (
	SuspendedByOperator SuspensionReason = "customer_suspended"
	SuspendedOverQuota  SuspensionReason = "quota_exceeded"
)

// Valid reports whether r is a known reason.
func (r SuspensionReason) Valid() bool { return r == SuspendedByOperator || r == SuspendedOverQuota }

// CustomerState is a customer's effective delivery state (responses only).
type CustomerState string

const (
	CustomerActive    CustomerState = "active"
	CustomerSuspended CustomerState = "suspended"  // by an operator
	CustomerOverQuota CustomerState = "over_quota" // quota exceeded, action suspend
)

// Customer is a CDN customer (meridian.customer/v1, resource "customer").
type Customer struct {
	Schema string `json:"schema"`
	ID     string `json:"id"` // cust_...
	Name   string `json:"name"`
	Email  string `json:"email"`
	// Domains are claimed domains (lowercase host names); each covers
	// itself and its subdomains.
	Domains  []string      `json:"domains"`
	ShareIDs []string      `json:"share_ids"`
	Quota    CustomerQuota `json:"quota"`
	// Suspended is the operator's suspension.
	Suspended     bool   `json:"suspended"`
	SuspendReason string `json:"suspend_reason,omitempty"`
	Revision      uint64 `json:"revision"`
	// State and Usage are live values in responses only (never stored).
	State CustomerState  `json:"state,omitempty"`
	Usage *CustomerUsage `json:"usage,omitempty"`
}

// CustomerRequest creates or replaces a customer
// (meridian.customer_request/v1). Domains are normalized like service
// domains; an empty quota action means advisory. Suspension is changed
// only through CustomerSuspension.
type CustomerRequest struct {
	Schema   string        `json:"schema"`
	Name     string        `json:"name"`
	Email    string        `json:"email"`
	Domains  []string      `json:"domains"`
	ShareIDs []string      `json:"share_ids"`
	Quota    CustomerQuota `json:"quota"`
}

// CustomerSuspension suspends or resumes a customer
// (meridian.customer_suspension/v1).
type CustomerSuspension struct {
	Schema    string `json:"schema"`
	Suspended bool   `json:"suspended"`
	Reason    string `json:"reason,omitempty"`
}

// ServiceUsage is one service's usage: in heartbeats, cumulative counters
// since the agent's boot; in CustomerUsage, the period's totals.
type ServiceUsage struct {
	ServiceID string `json:"service_id"`
	Requests  uint64 `json:"requests"`
	Bytes     uint64 `json:"bytes"`
}

// CustomerUsage is a customer's usage in one period
// (meridian.customer_usage/v1).
type CustomerUsage struct {
	Schema     string `json:"schema"`
	CustomerID string `json:"customer_id"`
	// Period is the calendar month (UTC), "YYYY-MM".
	Period   string    `json:"period"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Requests uint64    `json:"requests"`
	Bytes    uint64    `json:"bytes"`
	// ExceededAt is when a quota was first exceeded in this period.
	ExceededAt *time.Time `json:"exceeded_at,omitempty"`
	// Services breaks usage down by service (detail endpoint only).
	Services []ServiceUsage `json:"services,omitempty"`
}

// UsagePeriod returns the period containing t and its bounds.
func UsagePeriod(t time.Time) (period string, start, end time.Time) {
	t = t.UTC()
	start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start.Format("2006-01"), start, start.AddDate(0, 1, 0)
}

// ParseUsagePeriod checks a "YYYY-MM" period and returns its bounds.
func ParseUsagePeriod(p string) (start, end time.Time, err error) {
	t, perr := time.Parse("2006-01", p)
	if perr != nil || len(p) != 7 {
		return start, end, Errorf(CodeInvalidArgument, "period %q must be YYYY-MM", p).WithField("period")
	}
	_, start, end = UsagePeriod(t)
	return start, end, nil
}

// DomainCovers reports whether claim covers domain d (equal, or d is a
// subdomain of claim).
func DomainCovers(claim, d string) bool {
	return d == claim || strings.HasSuffix(d, "."+claim)
}

// DomainsOverlap reports whether two claims cover a common domain.
func DomainsOverlap(a, b string) bool { return DomainCovers(a, b) || DomainCovers(b, a) }

var emailRe = regexp.MustCompile(`^[^@\s<>"]+@[^@\s<>"]+\.[^@\s<>".]+$`)

func validateCustomerBody(name, email string, domains, shareIDs []string, q CustomerQuota) error {
	if strings.TrimSpace(name) == "" || !validText(name, 128) {
		return NewError(CodeInvalidArgument, "name must be 1-128 printable characters").WithField("name")
	}
	if len(email) > 254 || !emailRe.MatchString(email) {
		return NewError(CodeInvalidArgument, "email must be an address such as ops@example.com").WithField("email")
	}
	if len(domains) > MaxCustomerDomains {
		return Errorf(CodeInvalidArgument, "at most %d domains", MaxCustomerDomains).WithField("domains")
	}
	for i, d := range domains {
		f := fmt.Sprintf("domains[%d]", i)
		if err := ValidateDomain(d); err != nil {
			return err.(*Error).WithField(f)
		}
		if !strings.Contains(d, ".") {
			return Errorf(CodeInvalidArgument, "claim %q must have at least two labels", d).WithField(f)
		}
		for _, o := range domains[:i] {
			if DomainsOverlap(o, d) {
				return Errorf(CodeInvalidArgument, "domain %q overlaps %q", d, o).WithField(f)
			}
		}
	}
	if err := validateIDList(shareIDs, PrefixShare, "share_ids", MaxCustomerShares); err != nil {
		return err
	}
	if !q.Action.Valid() {
		return Errorf(CodeInvalidArgument, "quota action must be %q or %q", QuotaAdvisory, QuotaSuspend).WithField("quota.action")
	}
	if q.Requests > MaxQuotaRequests {
		return Errorf(CodeInvalidArgument, "requests quota must be at most %d", uint64(MaxQuotaRequests)).WithField("quota.requests")
	}
	if q.Bytes > MaxQuotaBytes {
		return Errorf(CodeInvalidArgument, "bytes quota must be at most %d", uint64(MaxQuotaBytes)).WithField("quota.bytes")
	}
	return nil
}

// Validate checks Customer invariants.
func (c *Customer) Validate() error {
	if err := CheckSchema(c.Schema, SchemaCustomer); err != nil {
		return err
	}
	if err := ValidateID(c.ID, PrefixCustomer); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateCustomerBody(c.Name, c.Email, c.Domains, c.ShareIDs, c.Quota); err != nil {
		return err
	}
	if !validText(c.SuspendReason, maxReasonLen) || (!c.Suspended && c.SuspendReason != "") {
		return Errorf(CodeInvalidArgument, "suspend_reason must be at most %d printable bytes and only set while suspended", maxReasonLen).WithField("suspend_reason")
	}
	if c.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	return nil
}

// Customer builds the normalized customer for id at revision rev, keeping
// the suspension of cur (nil: not suspended).
func (r *CustomerRequest) Customer(id string, rev uint64, cur *Customer) Customer {
	c := Customer{Schema: SchemaCustomer, ID: id, Name: strings.TrimSpace(r.Name), Email: strings.TrimSpace(r.Email),
		Domains: []string{}, ShareIDs: append([]string{}, r.ShareIDs...), Quota: r.Quota, Revision: rev}
	for _, d := range r.Domains {
		c.Domains = append(c.Domains, NormalizeDomain(d))
	}
	if c.Quota.Action == "" {
		c.Quota.Action = QuotaAdvisory
	}
	if cur != nil {
		c.Suspended, c.SuspendReason = cur.Suspended, cur.SuspendReason
	}
	return c
}

// Validate checks a CustomerRequest after normalization.
func (r *CustomerRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCustomerRequest); err != nil {
		return err
	}
	c := r.Customer(PrefixCustomer+"_"+strings.Repeat("0", 26), 1, nil)
	return validateCustomerBody(c.Name, c.Email, c.Domains, c.ShareIDs, c.Quota)
}

// Validate checks CustomerSuspension invariants.
func (s *CustomerSuspension) Validate() error {
	if err := CheckSchema(s.Schema, SchemaCustomerSuspension); err != nil {
		return err
	}
	if !validText(s.Reason, maxReasonLen) || (!s.Suspended && s.Reason != "") {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes and only set when suspending", maxReasonLen).WithField("reason")
	}
	return nil
}

func validateUsageReports(us []ServiceUsage) error {
	if len(us) > MaxUsageReports {
		return Errorf(CodeInvalidArgument, "at most %d usage reports", MaxUsageReports).WithField("usage")
	}
	seen := map[string]bool{}
	for i, u := range us {
		f := fmt.Sprintf("usage[%d].service_id", i)
		if err := ValidateID(u.ServiceID, PrefixService); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[u.ServiceID] {
			return NewError(CodeInvalidArgument, "duplicate service").WithField(f)
		}
		seen[u.ServiceID] = true
	}
	return nil
}
