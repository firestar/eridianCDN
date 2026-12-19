package tenancy

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "tenancy"}

// DefaultFlushEvery is how often buffered usage is written and quotas are
// evaluated.
const DefaultFlushEvery = 10 * time.Second

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Now is the clock for usage periods in reads (writes use the store's
	// transaction clock).
	Now func() time.Time
	// Changed is called after writes that change delivery (suspension,
	// quota enforcement) so snapshots are rebuilt at once
	// (control.Service.Notify).
	Changed func()
	// FlushEvery bounds how long reported usage stays only in memory
	// (default 10s). Unflushed usage is recounted from edge counters after
	// a controller restart.
	FlushEvery time.Duration
}

// Service manages customers, ownership checks, metering and quotas. It is
// the "controller.tenancy" lifecycle service (usage flushes and period
// rollover) and serves the customer API (Routes).
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger

	mu      sync.Mutex
	pending map[counterKey]counter
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FlushEvery <= 0 {
		opts.FlushEvery = DefaultFlushEvery
	}
	return &Service{src: src, opts: opts, log: opts.Logger, pending: map[counterKey]counter{}}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.tenancy" }

// Run flushes usage and evaluates quotas every FlushEvery until ctx ends,
// then flushes once more.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	t := time.NewTicker(s.opts.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := s.Flush(context.Background()); err != nil {
				s.log.Error("usage flush failed at shutdown", "err", err)
			}
			return nil
		case <-t.C:
			if err := s.Flush(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("usage flush failed; retrying", "err", err)
			}
		}
	}
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func validID(id string) error {
	if err := apiv1.ValidateID(id, apiv1.PrefixCustomer); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	return nil
}

// stored is c as persisted (no live fields).
func stored(c apiv1.Customer) json.RawMessage {
	c.State, c.Usage = "", nil
	return mustJSON(c)
}

func eventData(c apiv1.Customer) json.RawMessage {
	return mustJSON(map[string]any{"name": c.Name, "domains": c.Domains, "share_ids": c.ShareIDs,
		"quota": c.Quota, "suspended": c.Suspended})
}

// CheckService implements publish.Tenancy.
func (s *Service) CheckService(r *store.ReadTx, sv *apiv1.Service) error { return CheckService(r, sv) }

// Suspension implements publish.Tenancy.
func (s *Service) Suspension(r *store.ReadTx, id string) (apiv1.SuspensionReason, error) {
	return Suspension(r, id)
}

// CreateCustomer adds a customer.
func (s *Service) CreateCustomer(ctx context.Context, actor apiv1.Actor, req apiv1.CustomerRequest) (apiv1.Customer, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Customer{}, err
	}
	c := req.Customer(apiv1.NewID(apiv1.PrefixCustomer), 1, nil)
	if err := c.Validate(); err != nil {
		return apiv1.Customer{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkCustomer(&tx.ReadTx, &c, c.ShareIDs); err != nil {
			return err
		}
		if _, err := tx.Create(apiv1.ResourceCustomer, c.ID, stored(c), store.Change{Actor: actor, Summary: "customer created",
			EventData: eventData(c)}); err != nil {
			return err
		}
		return usageFor(&tx.ReadTx, &c, tx.Now())
	})
	return c, err
}

// GetCustomer returns customer id with its live state and usage.
func (s *Service) GetCustomer(ctx context.Context, id string) (c apiv1.Customer, err error) {
	if err := validID(id); err != nil {
		return c, err
	}
	st, err := s.store()
	if err != nil {
		return c, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if c, err = loadCustomer(r, id); err != nil {
			return err
		}
		return usageFor(r, &c, s.now())
	})
	return c, err
}

// ListCustomers pages customers by ID.
func (s *Service) ListCustomers(ctx context.Context, after string, limit int) ([]apiv1.Customer, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.Customer
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceCustomer, after, limit)
		if err != nil {
			return err
		}
		now := s.now()
		for _, x := range res {
			c, err := decodeCustomer(x)
			if err != nil {
				return err
			}
			if err := usageFor(r, &c, now); err != nil {
				return err
			}
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

// UpdateCustomer replaces customer id at revision expected (suspension is
// kept). An identical request makes no new revision. Quota changes take
// effect at once.
func (s *Service) UpdateCustomer(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.CustomerRequest) (apiv1.Customer, error) {
	if err := validID(id); err != nil {
		return apiv1.Customer{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Customer{}, err
	}
	var c apiv1.Customer
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		changed = false
		cur, err := loadCustomer(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCustomer, id, expected, cur.Revision); err != nil {
			return err
		}
		c = req.Customer(id, cur.Revision, &cur)
		if bytes.Equal(stored(c), stored(cur)) {
			c = cur
			return usageFor(&tx.ReadTx, &c, tx.Now())
		}
		c.Revision = expected + 1
		if err := c.Validate(); err != nil {
			return err
		}
		var added []string
		for _, sid := range c.ShareIDs {
			if !slices.Contains(cur.ShareIDs, sid) {
				added = append(added, sid)
			}
		}
		if err := checkCustomer(&tx.ReadTx, &c, added); err != nil {
			return err
		}
		if _, err := tx.Update(apiv1.ResourceCustomer, id, expected, stored(c), store.Change{Actor: actor, Summary: "customer updated",
			EventData: eventData(c)}); err != nil {
			return err
		}
		if _, err := evaluate(tx, c, "quota_changed"); err != nil {
			return err
		}
		changed = true
		return usageFor(&tx.ReadTx, &c, tx.Now())
	})
	if err == nil && changed {
		s.changed()
	}
	return c, err
}

// SetSuspension suspends or resumes customer id at revision expected.
// Every owned service is refused by edges as soon as their snapshots
// update, and by partitioned edges at the latest after the service's
// policy TTL.
func (s *Service) SetSuspension(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.CustomerSuspension) (apiv1.Customer, error) {
	if err := validID(id); err != nil {
		return apiv1.Customer{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Customer{}, err
	}
	var c apiv1.Customer
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		changed = false
		cur, err := loadCustomer(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCustomer, id, expected, cur.Revision); err != nil {
			return err
		}
		c = cur
		c.Suspended, c.SuspendReason = req.Suspended, req.Reason
		if c.Suspended == cur.Suspended && c.SuspendReason == cur.SuspendReason {
			return usageFor(&tx.ReadTx, &c, tx.Now())
		}
		c.Revision = expected + 1
		summary := "customer resumed"
		if c.Suspended {
			summary = "customer suspended"
		}
		data := map[string]any{"suspended": c.Suspended, "reason": c.SuspendReason}
		if _, err := tx.Update(apiv1.ResourceCustomer, id, expected, stored(c), store.Change{Actor: actor, Summary: summary,
			EventData: mustJSON(data)}); err != nil {
			return err
		}
		typ := "customer.resumed"
		if c.Suspended {
			typ = "customer.suspended"
		}
		ev := quotaEvent(typ, c, data)
		ev.Actor = actor
		if _, err := tx.Append(ev); err != nil {
			return err
		}
		changed = true
		return usageFor(&tx.ReadTx, &c, tx.Now())
	})
	if err == nil && changed {
		s.changed()
	}
	return c, err
}

// DeleteCustomer removes customer id; refused while it owns services.
// Its usage history is kept.
func (s *Service) DeleteCustomer(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := validID(id); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadCustomer(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCustomer, id, expected, cur.Revision); err != nil {
			return err
		}
		svcs, err := listServices(&tx.ReadTx)
		if err != nil {
			return err
		}
		for _, sv := range svcs {
			if sv.CustomerID == id {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "customer still owns service %s; reassign or unpublish it first", sv.ID).
					WithDetail("service_id", sv.ID)
			}
		}
		if _, err := tx.Exec(`DELETE FROM tenancy_quota WHERE customer_id = ?`, id); err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceCustomer, id, expected, store.Change{Actor: actor, Summary: "customer deleted",
			EventData: eventData(cur)})
		return err
	})
}
