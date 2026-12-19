package tenancy

import (
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

const maxBody = 64 << 10

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func handler(f func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

func writeDoc(w http.ResponseWriter, status int, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	httpapi.WriteJSON(w, status, v)
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

// Routes registers the customer API on the controller's /api/ mux (behind
// auth.Service.Protect; session + CSRF). Customer-scoped users (card 20)
// see and change only their customers; others answer not_found. Creating
// and deleting customers and changing their domains, share links or quota
// need customer.manage with infrastructure scope.
//
//	GET    /api/v1/customers                    customer.read   Page[meridian.customer/v1] (after, limit)
//	POST   /api/v1/customers                    customer.manage meridian.customer_request/v1 -> 201 meridian.customer/v1
//	GET    /api/v1/customers/{id}               customer.read   meridian.customer/v1 + ETag (live state, current usage)
//	PUT    /api/v1/customers/{id}               customer.edit   If-Match + meridian.customer_request/v1 -> meridian.customer/v1
//	DELETE /api/v1/customers/{id}               customer.manage If-Match -> 204 (refused while it owns services)
//	POST   /api/v1/customers/{id}/suspension    customer.edit   If-Match + meridian.customer_suspension/v1 -> meridian.customer/v1
//	GET    /api/v1/customers/{id}/usage         customer.read   meridian.customer_usage/v1 (period=YYYY-MM, default current)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	// scoped runs f only when the caller's scope covers the {id} customer.
	scoped := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			id := r.PathValue("id")
			if err := a.CheckCustomer(r, perm, id, apiv1.ResourceCustomer, id); err != nil {
				return err
			}
			return f(w, r)
		}))
	}
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return scoped(auth.PermCustomerRead, f)
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return scoped(auth.PermCustomerEdit, f)
	}
	manage := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermCustomerManage, handler(func(w http.ResponseWriter, r *http.Request) error {
			if err := a.RequireInfrastructure(r, auth.PermCustomerManage, "creating or deleting customers"); err != nil {
				return err
			}
			return f(w, r)
		}))
	}
	mux.Handle("GET /api/v1/customers", a.Require(auth.PermCustomerRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		var (
			items []apiv1.Customer
			err   error
		)
		if sc := auth.ScopeFrom(r.Context()); sc.All() {
			items, err = s.ListCustomers(r.Context(), q.Get("after"), limit)
		} else {
			items, err = s.listScoped(r, sc.CustomerIDs(), q.Get("after"), pageLimit(limit))
		}
		if err != nil {
			return err
		}
		p := apiv1.Page[apiv1.Customer]{Items: items}
		if p.Items == nil {
			p.Items = []apiv1.Customer{}
		}
		if n := len(items); n > 0 && n == pageLimit(limit) {
			p.NextCursor = items[n-1].ID
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, p)
		return nil
	})))
	mux.Handle("POST /api/v1/customers", manage(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.CustomerRequest
		if err := readJSON(w, r, apiv1.SchemaCustomerRequest, &req); err != nil {
			return err
		}
		c, err := s.CreateCustomer(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, c.Revision, c)
		return nil
	}))
	mux.Handle("GET /api/v1/customers/{id}", read(func(w http.ResponseWriter, r *http.Request) error {
		c, err := s.GetCustomer(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		writeDoc(w, http.StatusOK, c.Revision, c)
		return nil
	}))
	mux.Handle("PUT /api/v1/customers/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.CustomerRequest
		if err := readJSON(w, r, apiv1.SchemaCustomerRequest, &req); err != nil {
			return err
		}
		if !auth.ScopeFrom(r.Context()).All() {
			// Ownership and quota decide what a customer may publish and
			// consume; scoped members may not widen their own reach.
			cur, err := s.GetCustomer(r.Context(), r.PathValue("id"))
			if err != nil {
				return err
			}
			if next := req.Customer(cur.ID, cur.Revision, &cur); !sameSet(next.Domains, cur.Domains) ||
				!sameSet(next.ShareIDs, cur.ShareIDs) || next.Quota != cur.Quota {
				if err := a.RequireInfrastructure(r, auth.PermCustomerManage, "changing a customer's domains, share links or quota"); err != nil {
					return err
				}
			}
		}
		c, err := s.UpdateCustomer(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, c.Revision, c)
		return nil
	}))
	mux.Handle("DELETE /api/v1/customers/{id}", manage(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteCustomer(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("POST /api/v1/customers/{id}/suspension", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.CustomerSuspension
		if err := readJSON(w, r, apiv1.SchemaCustomerSuspension, &req); err != nil {
			return err
		}
		if !auth.ScopeFrom(r.Context()).All() {
			// Suspension is an operator control (billing, abuse): scoped
			// members may suspend their customer, but not lift or reword a
			// suspension. If-Match must name the revision checked here, so
			// the write (which re-checks it) cannot land on a newer state.
			cur, err := s.GetCustomer(r.Context(), r.PathValue("id"))
			if err != nil {
				return err
			}
			if err := apiv1.CheckRevision(apiv1.ResourceCustomer, cur.ID, rev, cur.Revision); err != nil {
				return err
			}
			if cur.Suspended && (!req.Suspended || req.Reason != cur.SuspendReason) {
				if err := a.RequireInfrastructure(r, auth.PermCustomerManage, "lifting or changing a customer's suspension"); err != nil {
					return err
				}
			}
		}
		c, err := s.SetSuspension(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, c.Revision, c)
		return nil
	}))
	mux.Handle("GET /api/v1/customers/{id}/usage", read(func(w http.ResponseWriter, r *http.Request) error {
		u, err := s.Usage(r.Context(), r.PathValue("id"), r.URL.Query().Get("period"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, u)
		return nil
	}))
}

// listScoped pages through a customer-scoped caller's customers (ids
// sorted) after the cursor. Customers deleted since the grant are skipped.
func (s *Service) listScoped(r *http.Request, ids []string, after string, limit int) ([]apiv1.Customer, error) {
	var out []apiv1.Customer
	for _, id := range ids {
		if id <= after {
			continue
		}
		c, err := s.GetCustomer(r.Context(), id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if out = append(out, c); len(out) == limit {
			break
		}
	}
	return out, nil
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
