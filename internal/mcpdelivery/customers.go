package mcpdelivery

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// CustomerIn names a customer.
type CustomerIn struct {
	CustomerID string `json:"customer_id" jsonschema:"customer ID (cust_...)"`
	Period     string `json:"period,omitempty" jsonschema:"usage month YYYY-MM (UTC); default the current month"`
}

// CustomerDetail is a customer with its usage.
type CustomerDetail struct {
	Customer apiv1.Customer      `json:"customer"`
	Usage    apiv1.CustomerUsage `json:"usage"`
}

// CustomerCreateIn creates a customer.
type CustomerCreateIn struct {
	Name          string   `json:"name"`
	Email         string   `json:"email" jsonschema:"billing/operations contact"`
	Domains       []string `json:"domains,omitempty" jsonschema:"claimed domains; each covers itself and its subdomains"`
	ShareIDs      []string `json:"share_ids,omitempty" jsonschema:"shares the customer's services may publish (share_...)"`
	QuotaRequests uint64   `json:"quota_requests,omitempty" jsonschema:"monthly request quota (0 unlimited)"`
	QuotaBytes    uint64   `json:"quota_bytes,omitempty" jsonschema:"monthly response byte quota (0 unlimited)"`
	QuotaAction   string   `json:"quota_action,omitempty" jsonschema:"advisory (default) or suspend when a quota is exceeded"`
}

// CustomerUpdateIn changes a customer. Unset fields keep their value;
// lists replace the whole list.
type CustomerUpdateIn struct {
	CustomerID       string   `json:"customer_id" jsonschema:"customer ID (cust_...)"`
	Name             string   `json:"name,omitempty"`
	Email            string   `json:"email,omitempty"`
	Domains          []string `json:"domains,omitempty" jsonschema:"new full list of claimed domains"`
	ShareIDs         []string `json:"share_ids,omitempty" jsonschema:"new full list of linked shares"`
	QuotaRequests    *uint64  `json:"quota_requests,omitempty" jsonschema:"monthly request quota (0 unlimited)"`
	QuotaBytes       *uint64  `json:"quota_bytes,omitempty" jsonschema:"monthly response byte quota (0 unlimited)"`
	QuotaAction      string   `json:"quota_action,omitempty"`
	ExpectedRevision uint64   `json:"expected_revision,omitempty" jsonschema:"fail unless the customer is still at this revision"`
	Confirm          string   `json:"confirm,omitempty"`
}

// CustomerPreview is a customer change and what it affects.
type CustomerPreview struct {
	Current  apiv1.Customer        `json:"current"`
	Proposed apiv1.CustomerRequest `json:"proposed"`
	Changes  []FieldChange         `json:"changes"`
	// AffectedServices are owned services using a removed domain claim or
	// share link (needs service.read).
	AffectedServices []string `json:"affected_services,omitempty"`
	OwnedServices    *int     `json:"owned_services,omitempty"`
}

// SuspensionIn suspends or resumes a customer.
type SuspensionIn struct {
	CustomerID       string `json:"customer_id" jsonschema:"customer ID (cust_...)"`
	Suspended        bool   `json:"suspended" jsonschema:"true suspends every owned service; false resumes them"`
	Reason           string `json:"reason,omitempty" jsonschema:"why (shown to operators)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the customer is still at this revision"`
	Confirm          string `json:"confirm,omitempty"`
}

// CustomerDeleteIn deletes a customer.
type CustomerDeleteIn struct {
	CustomerID       string `json:"customer_id" jsonschema:"customer ID (cust_...)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the customer is still at this revision"`
	Confirm          string `json:"confirm,omitempty"`
}

// CustomerImpact lists what a customer action reaches.
type CustomerImpact struct {
	Customer      apiv1.Customer `json:"customer"`
	OwnedServices []string       `json:"owned_services,omitempty" jsonschema:"services the customer owns (needs service.read)"`
}

var quotaActions = []string{string(apiv1.QuotaAdvisory), string(apiv1.QuotaSuspend)}

func (m *module) customers(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customers", Title: "List customers", Group: g,
		Permissions: []string{permCustomerRead}, ReadOnly: true, Schema: mcpserver.PageSchema,
		Description: "List customers (claimed domains, linked shares, quotas, state, current usage). Customer-scoped owners see only " +
			"their customers. Paginated."},
		func(ctx context.Context, c *mcpserver.Call, in ListIn) (mcpserver.Page[apiv1.Customer], error) {
			return mcpserver.ListControllerPage[apiv1.Customer](ctx, c.Controller, "/api/v1/customers", nil, in.Cursor, in.Limit)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customer", Title: "Customer detail and usage", Group: g,
		Permissions: []string{permCustomerRead}, ReadOnly: true,
		Description: "Show one customer with its live state and its usage for a month (requests and bytes, per service, when a quota was exceeded)."},
		func(ctx context.Context, c *mcpserver.Call, in CustomerIn) (CustomerDetail, error) {
			if err := validID(in.CustomerID, apiv1.PrefixCustomer, "customer_id"); err != nil {
				return CustomerDetail{}, err
			}
			var out CustomerDetail
			p := "/api/v1/customers/" + esc(in.CustomerID)
			if err := get(ctx, c, p, nil, &out.Customer); err != nil {
				return CustomerDetail{}, err
			}
			var q url.Values
			if in.Period != "" {
				if _, _, err := apiv1.ParseUsagePeriod(in.Period); err != nil {
					return CustomerDetail{}, apiv1.NewError(apiv1.CodeInvalidArgument, "period must be YYYY-MM").WithField("period")
				}
				q = url.Values{"period": {in.Period}}
			}
			err := get(ctx, c, p+"/usage", q, &out.Usage)
			return out, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customer_create", Title: "Create a customer", Group: g,
		Permissions: []string{permCustomerManage},
		Description: "Create a customer with domain claims, share links and monthly quotas. Claims may not overlap another customer's. " +
			"Needs customer.manage with infrastructure scope.",
		Schema: enumOf("quota_action", quotaActions...)},
		func(ctx context.Context, c *mcpserver.Call, in CustomerCreateIn) (apiv1.Customer, error) {
			if err := requireInfrastructure(c, permCustomerManage, "creating customers"); err != nil {
				return apiv1.Customer{}, err
			}
			req := apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: in.Name, Email: in.Email, Domains: orEmpty(in.Domains),
				ShareIDs: orEmpty(in.ShareIDs), Quota: apiv1.CustomerQuota{Requests: in.QuotaRequests, Bytes: in.QuotaBytes, Action: apiv1.QuotaAction(in.QuotaAction)}}
			if req.Quota.Action == "" {
				req.Quota.Action = apiv1.QuotaAdvisory
			}
			if err := req.Validate(); err != nil {
				return apiv1.Customer{}, err
			}
			var cu apiv1.Customer
			err := post(ctx, c, "/api/v1/customers", 0, req, &cu)
			return cu, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customer_update", Title: "Change a customer", Group: g,
		Permissions: []string{permCustomerEdit}, Destructive: true,
		Description: "Change a customer's name, contact, domain claims, share links or quotas. Removing claims or links, tightening a quota " +
			"or switching to suspend-on-quota can stop owned services: those changes return the impact (affected services) and a " +
			"confirmation code first; call again with confirm=<code>. Changing claims, links or quotas needs customer.manage with infrastructure scope.",
		Schema: schemas(confirmSchema, enumOf("quota_action", quotaActions...))}, m.customerUpdate)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customer_suspension", Title: "Suspend or resume a customer", Group: g,
		Permissions: []string{permCustomerEdit}, Destructive: true,
		Description: "Suspend a customer (edges refuse every owned service with 403, partitioned edges within the policy TTL) or resume it. " +
			"Returns the impact and a confirmation code; call again with confirm=<code>. Lifting or rewording a suspension needs " +
			"customer.manage with infrastructure scope.", Schema: confirmSchema}, m.customerSuspension)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_customer_delete", Title: "Delete a customer", Group: g,
		Permissions: []string{permCustomerManage}, Destructive: true,
		Description: "Delete a customer that owns no services (its claims and links are released). Returns the impact and a " +
			"confirmation code; call again with confirm=<code>. Needs customer.manage with infrastructure scope.", Schema: confirmSchema}, m.customerDelete)
}

// ownedServices lists the services owned by customer id, when the
// credential may read services (nil, false otherwise).
func ownedServices(ctx context.Context, c *mcpserver.Call, id string) ([]apiv1.Service, bool, error) {
	if !c.Has(permServiceRead) {
		return nil, false, nil
	}
	var out []apiv1.Service
	cursor := ""
	for range 50 { // 10,000 services
		p, err := mcpserver.ListControllerPage[apiv1.Service](ctx, c.Controller, "/api/v1/services", nil, cursor, mcpserver.MaxPageLimit)
		if err != nil {
			return nil, false, err
		}
		for _, s := range p.Items {
			if s.CustomerID == id {
				out = append(out, s)
			}
		}
		if !p.HasMore {
			return out, true, nil
		}
		cursor = p.NextCursor
	}
	return out, false, nil
}

func serviceIDs(ss []apiv1.Service) []string {
	ids := make([]string, len(ss))
	for i, s := range ss {
		ids[i] = s.ID + " (" + s.Name + ")"
	}
	return ids
}

func loadCustomer(ctx context.Context, c *mcpserver.Call, id string, want uint64) (apiv1.Customer, error) {
	if err := validID(id, apiv1.PrefixCustomer, "customer_id"); err != nil {
		return apiv1.Customer{}, err
	}
	var cu apiv1.Customer
	if err := get(ctx, c, "/api/v1/customers/"+esc(id), nil, &cu); err != nil {
		return apiv1.Customer{}, err
	}
	return cu, expect(apiv1.ResourceCustomer, cu.ID, want, cu.Revision)
}

// tighter reports whether limit next is stricter than cur (0 = unlimited).
func tighter(cur, next uint64) bool { return next != 0 && (cur == 0 || next < cur) }

func (m *module) customerUpdate(ctx context.Context, c *mcpserver.Call, in CustomerUpdateIn) (Change[CustomerPreview, apiv1.Customer], error) {
	type out = Change[CustomerPreview, apiv1.Customer]
	cur, err := loadCustomer(ctx, c, in.CustomerID, in.ExpectedRevision)
	if err != nil {
		return out{}, err
	}
	req := apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: cur.Name, Email: cur.Email, Domains: orEmpty(cur.Domains),
		ShareIDs: orEmpty(cur.ShareIDs), Quota: cur.Quota}
	if in.Name != "" {
		req.Name = in.Name
	}
	if in.Email != "" {
		req.Email = in.Email
	}
	if in.Domains != nil {
		req.Domains = make([]string, len(in.Domains))
		for i, d := range in.Domains {
			req.Domains[i] = apiv1.NormalizeDomain(d)
		}
	}
	if in.ShareIDs != nil {
		req.ShareIDs = in.ShareIDs
	}
	if in.QuotaRequests != nil {
		req.Quota.Requests = *in.QuotaRequests
	}
	if in.QuotaBytes != nil {
		req.Quota.Bytes = *in.QuotaBytes
	}
	if in.QuotaAction != "" {
		req.Quota.Action = apiv1.QuotaAction(in.QuotaAction)
	}
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	var changes []FieldChange
	add := func(f string, a, b any, same bool) {
		if !same {
			changes = append(changes, FieldChange{Field: f, From: a, To: b})
		}
	}
	add("name", cur.Name, req.Name, cur.Name == req.Name)
	add("email", cur.Email, req.Email, cur.Email == req.Email)
	add("domains", cur.Domains, req.Domains, sameSet(cur.Domains, req.Domains))
	add("share_ids", cur.ShareIDs, req.ShareIDs, sameSet(cur.ShareIDs, req.ShareIDs))
	add("quota", cur.Quota, req.Quota, cur.Quota == req.Quota)
	if len(changes) == 0 {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "nothing to change: every field equals the current customer").WithField("customer_id")
	}
	ownership := !sameSet(cur.Domains, req.Domains) || !sameSet(cur.ShareIDs, req.ShareIDs) || cur.Quota != req.Quota
	if ownership {
		if err := requireInfrastructure(c, permCustomerManage, "changing a customer's domains, share links or quota"); err != nil {
			return out{}, err
		}
	}
	lostDomains, lostShares := removed(cur.Domains, req.Domains), removed(cur.ShareIDs, req.ShareIDs)
	q, nq := cur.Quota, req.Quota
	risky := len(lostDomains) > 0 || len(lostShares) > 0 || tighter(q.Requests, nq.Requests) || tighter(q.Bytes, nq.Bytes) ||
		(nq.Action == apiv1.QuotaSuspend && q.Action != apiv1.QuotaSuspend)
	pv := CustomerPreview{Current: cur, Proposed: req, Changes: changes}
	imp := Impact{Action: "change customer " + cur.ID + " (" + cur.Name + ")", Disruptive: risky}
	for _, ch := range changes {
		imp.Summary = append(imp.Summary, fmt.Sprintf("%s: %v -> %v", ch.Field, ch.From, ch.To))
	}
	if risky {
		owned, complete, err := ownedServices(ctx, c, cur.ID)
		if err != nil {
			return out{}, err
		}
		var hit []apiv1.Service
		for _, s := range owned {
			uses := slices.Contains(lostShares, s.Origin.ShareID)
			for _, d := range s.Domains {
				for _, claim := range lostDomains {
					uses = uses || apiv1.DomainCovers(claim, d)
				}
			}
			if uses {
				hit = append(hit, s)
			}
		}
		pv.AffectedServices = serviceIDs(hit)
		if c.Has(permServiceRead) {
			n := len(owned)
			pv.OwnedServices = &n
		}
		if len(hit) > 0 {
			imp.Warnings = append(imp.Warnings, "owned services use a removed domain claim or share link (the controller may refuse the change): "+
				strings.Join(pv.AffectedServices, ", "))
		}
		if !complete {
			imp.Warnings = append(imp.Warnings, "owned services were not fully checked (needs service.read)")
		}
		if u := cur.Usage; u != nil && nq.Exceeded(u.Requests, u.Bytes) {
			msg := "current usage already exceeds the new quota"
			if nq.Action == apiv1.QuotaSuspend {
				msg += ": every owned service is suspended at once"
			}
			imp.Warnings = append(imp.Warnings, msg)
		} else if nq.Action == apiv1.QuotaSuspend {
			imp.Summary = append(imp.Summary, "exceeding a quota will suspend every owned service until the next month")
		}
	}
	return run(ctx, m, c, in.Confirm, plan[CustomerPreview, apiv1.Customer]{impact: imp, preview: pv, direct: !risky,
		bind: []any{cur.ID, cur.Revision, req},
		apply: func(ctx context.Context, _ string) (apiv1.Customer, error) {
			var cu apiv1.Customer
			err := send(ctx, c, http.MethodPut, "/api/v1/customers/"+esc(cur.ID), cur.Revision, req, &cu)
			return cu, err
		}})
}

func (m *module) customerSuspension(ctx context.Context, c *mcpserver.Call, in SuspensionIn) (Change[CustomerImpact, apiv1.Customer], error) {
	type out = Change[CustomerImpact, apiv1.Customer]
	cur, err := loadCustomer(ctx, c, in.CustomerID, in.ExpectedRevision)
	if err != nil {
		return out{}, err
	}
	req := apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: in.Suspended, Reason: strings.TrimSpace(in.Reason)}
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	if cur.Suspended == req.Suspended && cur.SuspendReason == req.Reason {
		return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "customer %s is already %s", cur.ID, map[bool]string{true: "suspended", false: "not suspended"}[cur.Suspended]).
			WithField("suspended")
	}
	if cur.Suspended && (!req.Suspended || req.Reason != cur.SuspendReason) {
		if err := requireInfrastructure(c, permCustomerManage, "lifting or changing a customer's suspension"); err != nil {
			return out{}, err
		}
	}
	owned, _, err := ownedServices(ctx, c, cur.ID)
	if err != nil {
		return out{}, err
	}
	pv := CustomerImpact{Customer: cur, OwnedServices: serviceIDs(owned)}
	count := "every owned service"
	if c.Has(permServiceRead) {
		count = fmt.Sprintf("%d owned services", len(owned))
	}
	imp := Impact{Disruptive: true}
	switch {
	case req.Suspended && !cur.Suspended:
		imp.Action = "suspend customer " + cur.ID + " (" + cur.Name + ")"
		imp.Summary = []string{"edges refuse " + count + " with 403 at once (partitioned edges within the service policy TTL)",
			"bindings stay placed, so resuming needs no new rollout"}
	case req.Suspended:
		imp.Action = "change the suspension reason of " + cur.ID
		imp.Summary = []string{"the customer stays suspended; reason: " + req.Reason}
	default:
		imp.Action = "resume customer " + cur.ID + " (" + cur.Name + ")"
		imp.Summary = []string{count + " serve requests again"}
		if cur.State == apiv1.CustomerOverQuota {
			imp.Warnings = append(imp.Warnings, "the customer is also over quota with action suspend; services stay refused until the quota is raised or the month ends")
		}
	}
	return run(ctx, m, c, in.Confirm, plan[CustomerImpact, apiv1.Customer]{impact: imp, preview: pv,
		bind: []any{cur.ID, cur.Revision, req},
		apply: func(ctx context.Context, _ string) (apiv1.Customer, error) {
			var cu apiv1.Customer
			err := post(ctx, c, "/api/v1/customers/"+esc(cur.ID)+"/suspension", cur.Revision, req, &cu)
			return cu, err
		}})
}

func (m *module) customerDelete(ctx context.Context, c *mcpserver.Call, in CustomerDeleteIn) (Change[CustomerImpact, Deleted], error) {
	type out = Change[CustomerImpact, Deleted]
	if err := requireInfrastructure(c, permCustomerManage, "deleting customers"); err != nil {
		return out{}, err
	}
	cur, err := loadCustomer(ctx, c, in.CustomerID, in.ExpectedRevision)
	if err != nil {
		return out{}, err
	}
	owned, _, err := ownedServices(ctx, c, cur.ID)
	if err != nil {
		return out{}, err
	}
	if len(owned) > 0 {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "customer %s still owns services %s; unpublish them or move them to another owner first",
			cur.ID, strings.Join(serviceIDs(owned), ", ")).WithField("customer_id").WithDetail("reason", "owns_services")
	}
	imp := Impact{Action: "delete customer " + cur.ID + " (" + cur.Name + ")", Disruptive: true,
		Summary: []string{"releases domain claims " + fmtAny(cur.Domains) + " and share links " + fmtAny(cur.ShareIDs),
			"team members scoped to this customer lose access to it"}}
	if !c.Has(permServiceRead) {
		imp.Warnings = append(imp.Warnings, "owned services were not checked (needs service.read); the controller refuses while the customer owns services")
	}
	return run(ctx, m, c, in.Confirm, plan[CustomerImpact, Deleted]{impact: imp, preview: CustomerImpact{Customer: cur},
		bind: []any{cur.ID, cur.Revision},
		apply: func(ctx context.Context, _ string) (Deleted, error) {
			if err := send(ctx, c, http.MethodDelete, "/api/v1/customers/"+esc(cur.ID), cur.Revision, nil, nil); err != nil {
				return Deleted{}, err
			}
			return Deleted{Kind: string(apiv1.ResourceCustomer), ID: cur.ID, Deleted: true}, nil
		}})
}
