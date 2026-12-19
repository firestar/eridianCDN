package tenancy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

func decodeCustomer(res store.Resource) (apiv1.Customer, error) {
	var c apiv1.Customer
	if err := json.Unmarshal(res.Data, &c); err != nil {
		return c, apiv1.Wrap(apiv1.CodeInternal, err, "decode customer")
	}
	c.Revision = res.Revision
	c.State, c.Usage = "", nil
	return c, nil
}

func loadCustomer(r *store.ReadTx, id string) (apiv1.Customer, error) {
	res, err := r.Get(apiv1.ResourceCustomer, id)
	if err != nil {
		return apiv1.Customer{}, err
	}
	return decodeCustomer(res)
}

// listAll pages through every live resource of kind; fn returning false
// stops.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) (bool, error)) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			more, err := fn(res)
			if err != nil || !more {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func listCustomers(r *store.ReadTx) ([]apiv1.Customer, error) {
	var out []apiv1.Customer
	err := listAll(r, apiv1.ResourceCustomer, func(res store.Resource) (bool, error) {
		c, err := decodeCustomer(res)
		out = append(out, c)
		return err == nil, err
	})
	return out, err
}

func listServices(r *store.ReadTx) ([]apiv1.Service, error) {
	var out []apiv1.Service
	err := listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
		var sv apiv1.Service
		if err := json.Unmarshal(res.Data, &sv); err != nil {
			return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
		}
		sv.Revision = res.Revision
		out = append(out, sv)
		return true, nil
	})
	return out, err
}

func covered(claims []string, d string) bool {
	return slices.ContainsFunc(claims, func(c string) bool { return apiv1.DomainCovers(c, d) })
}

// CheckService enforces ownership for a service about to be written (in the
// writer's transaction): the owner must exist, every domain must be claimed
// by the owner and by no other customer, and the origin share must be
// linked to the owner. Unowned services may use only unclaimed domains.
func CheckService(r *store.ReadTx, sv *apiv1.Service) error {
	owner, err := checkDomains(r, sv.CustomerID, sv.Domains)
	if err != nil {
		return err
	}
	// Proxy services (card 26) publish no share: only their domains are owned.
	if owner != nil && !sv.Origin.IsProxy() && !slices.Contains(owner.ShareIDs, sv.Origin.ShareID) {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s is not linked to customer %s", sv.Origin.ShareID, owner.ID).
			WithField("origin.share_id")
	}
	return nil
}

// CheckDomains applies the service domain rules to other domain users such
// as certificates (card 27): customerID must exist, each domain (wildcards
// included) must be claimed by it and by no other customer; unowned (empty
// customerID) may use only unclaimed domains.
func CheckDomains(r *store.ReadTx, customerID string, domains []string) error {
	_, err := checkDomains(r, customerID, domains)
	return err
}

func checkDomains(r *store.ReadTx, customerID string, domains []string) (*apiv1.Customer, error) {
	custs, err := listCustomers(r)
	if err != nil {
		return nil, err
	}
	var owner *apiv1.Customer
	if customerID != "" {
		for i := range custs {
			if custs[i].ID == customerID {
				owner = &custs[i]
			}
		}
		if owner == nil {
			return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "customer %s does not exist", customerID).WithField("customer_id")
		}
	}
	for i, d := range domains {
		f := fmt.Sprintf("domains[%d]", i)
		for _, c := range custs {
			if c.ID != customerID && covered(c.Domains, d) {
				return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %q is claimed by another customer", d).
					WithField(f).WithDetail("customer_id", c.ID)
			}
		}
		if owner != nil && !covered(owner.Domains, d) {
			return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %q is not claimed by customer %s", d, owner.ID).WithField(f)
		}
	}
	return owner, nil
}

// checkCustomer enforces c's claims and links against other customers and
// every service (in the writer's transaction). added are share IDs new in
// this write; they must exist.
func checkCustomer(r *store.ReadTx, c *apiv1.Customer, added []string) error {
	custs, err := listCustomers(r)
	if err != nil {
		return err
	}
	for i, d := range c.Domains {
		for _, o := range custs {
			if o.ID == c.ID {
				continue
			}
			for _, od := range o.Domains {
				if apiv1.DomainsOverlap(d, od) {
					return apiv1.Errorf(apiv1.CodeAlreadyExists, "domain %q overlaps %q claimed by another customer", d, od).
						WithField(fmt.Sprintf("domains[%d]", i)).WithDetail("customer_id", o.ID)
				}
			}
		}
	}
	for _, id := range added {
		if _, err := r.Get(apiv1.ResourceShare, id); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s does not exist", id).
					WithField(fmt.Sprintf("share_ids[%d]", slices.Index(c.ShareIDs, id)))
			}
			return err
		}
	}
	svcs, err := listServices(r)
	if err != nil {
		return err
	}
	for _, sv := range svcs {
		if sv.CustomerID == c.ID {
			for _, d := range sv.Domains {
				if !covered(c.Domains, d) {
					return apiv1.Errorf(apiv1.CodeFailedPrecondition, "owned service %s uses domain %q, which would no longer be claimed", sv.ID, d).
						WithField("domains").WithDetail("service_id", sv.ID)
				}
			}
			if !sv.Origin.IsProxy() && !slices.Contains(c.ShareIDs, sv.Origin.ShareID) {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "owned service %s publishes share %s, which would no longer be linked", sv.ID, sv.Origin.ShareID).
					WithField("share_ids").WithDetail("service_id", sv.ID)
			}
			continue
		}
		for _, d := range sv.Domains {
			if covered(c.Domains, d) {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %q is used by service %s, which this customer does not own", d, sv.ID).
					WithField("domains").WithDetail("service_id", sv.ID)
			}
		}
	}
	return nil
}

// Blocked returns every suspended customer and why: operator suspension
// first, then enforced quota overages.
func Blocked(r *store.ReadTx) (map[string]apiv1.SuspensionReason, error) {
	out := map[string]apiv1.SuspensionReason{}
	rows, err := r.Query(`SELECT customer_id FROM tenancy_quota WHERE enforced = 1`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, store.DBError(r.Context(), err, "scan quota")
		}
		out[id] = apiv1.SuspendedOverQuota
	}
	if err := rows.Close(); err != nil {
		return nil, store.DBError(r.Context(), err, "scan quota")
	}
	if err := rows.Err(); err != nil {
		return nil, store.DBError(r.Context(), err, "scan quota")
	}
	err = listAll(r, apiv1.ResourceCustomer, func(res store.Resource) (bool, error) {
		c, err := decodeCustomer(res)
		if err == nil && c.Suspended {
			out[c.ID] = apiv1.SuspendedByOperator
		}
		return err == nil, err
	})
	// Quota rows of deleted customers block nothing.
	for id := range out {
		if _, gerr := r.Get(apiv1.ResourceCustomer, id); apiv1.CodeOf(gerr) == apiv1.CodeNotFound {
			delete(out, id)
		}
	}
	return out, err
}

// Suspension reports why customer id is suspended ("" when it is not or
// id is empty).
func Suspension(r *store.ReadTx, id string) (apiv1.SuspensionReason, error) {
	if id == "" {
		return "", nil
	}
	c, err := loadCustomer(r, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if c.Suspended {
		return apiv1.SuspendedByOperator, nil
	}
	var enforced int
	err = r.QueryRow(`SELECT enforced FROM tenancy_quota WHERE customer_id = ?`, id).Scan(&enforced)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", store.DBError(r.Context(), err, "read quota")
	case enforced == 1:
		return apiv1.SuspendedOverQuota, nil
	}
	return "", nil
}
