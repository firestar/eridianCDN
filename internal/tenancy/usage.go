package tenancy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

type counterKey struct{ node, service string }

type counter struct {
	boot            string
	requests, bytes uint64
}

// Record takes the cumulative usage counters node reported in a heartbeat
// for its agent boot. It only buffers them; Flush (run every FlushEvery)
// adds the differences to the stored usage. Reports are idempotent:
// repeated, retried or reordered heartbeats of one boot never count twice.
func (s *Service) Record(nodeID, bootID string, usage []apiv1.ServiceUsage) {
	if len(usage) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range usage {
		k := counterKey{nodeID, u.ServiceID}
		if old, ok := s.pending[k]; ok && old.boot == bootID && (u.Requests < old.requests || u.Bytes < old.bytes) {
			continue // older heartbeat of the same boot
		}
		s.pending[k] = counter{boot: bootID, requests: u.Requests, bytes: u.Bytes}
	}
}

func clamp(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// Flush writes buffered usage, then re-evaluates quotas of the customers
// whose usage changed and of overages left from an earlier period. Events
// it appends (quota changes) make internal/control rebuild snapshots.
func (s *Service) Flush(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	s.mu.Lock()
	batch := s.pending
	s.pending = map[counterKey]counter{}
	s.mu.Unlock()
	changed := false
	err = st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		changed = false
		now := tx.Now()
		period, _, _ := apiv1.UsagePeriod(now)
		owners := map[string]string{}
		touched := map[string]bool{}
		for k, c := range batch {
			owner, ok := owners[k.service]
			if !ok {
				sv, err := tx.Get(apiv1.ResourceService, k.service)
				switch {
				case err == nil:
					var x apiv1.Service
					if err := json.Unmarshal(sv.Data, &x); err != nil {
						return apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
					}
					owner = x.CustomerID
				case apiv1.CodeOf(err) != apiv1.CodeNotFound:
					return err
				}
				owners[k.service] = owner
			}
			var (
				boot       string
				preq, pbyt int64
			)
			err := tx.QueryRow(`SELECT boot_id, requests, bytes FROM tenancy_counters WHERE node_id = ? AND service_id = ?`,
				k.node, k.service).Scan(&boot, &preq, &pbyt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return store.DBError(ctx, err, "read usage counter")
			}
			req, byt := clamp(c.requests), clamp(c.bytes)
			dreq, dbyt := req, byt
			if err == nil && boot == c.boot {
				if req < preq || byt < pbyt {
					continue // stale report
				}
				dreq, dbyt = req-preq, byt-pbyt
			}
			if _, err := tx.Exec(`INSERT INTO tenancy_counters (node_id, service_id, boot_id, requests, bytes, updated_at)
VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (node_id, service_id) DO UPDATE SET boot_id = excluded.boot_id,
requests = excluded.requests, bytes = excluded.bytes, updated_at = excluded.updated_at`,
				k.node, k.service, c.boot, req, byt, store.Nanos(now)); err != nil {
				return err
			}
			if dreq == 0 && dbyt == 0 {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO tenancy_usage (period, customer_id, service_id, requests, bytes, updated_at)
VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (period, customer_id, service_id) DO UPDATE SET
requests = min(requests + excluded.requests, 9223372036854775807), bytes = min(bytes + excluded.bytes, 9223372036854775807),
updated_at = excluded.updated_at`, period, owner, k.service, dreq, dbyt, store.Nanos(now)); err != nil {
				return err
			}
			if owner != "" {
				touched[owner] = true
			}
		}
		// Overages from an earlier period end with it.
		rows, err := tx.Query(`SELECT customer_id FROM tenancy_quota WHERE period != ?`, period)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return store.DBError(ctx, err, "scan quota")
			}
			touched[id] = true
		}
		if err := rows.Close(); err != nil {
			return store.DBError(ctx, err, "scan quota")
		}
		for id := range touched {
			c, err := loadCustomer(&tx.ReadTx, id)
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				if _, err := tx.Exec(`DELETE FROM tenancy_quota WHERE customer_id = ?`, id); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			ch, err := evaluate(tx, c, "")
			if err != nil {
				return err
			}
			changed = changed || ch
		}
		return nil
	})
	if err != nil {
		// Put the batch back unless a newer report arrived meanwhile.
		s.mu.Lock()
		for k, c := range batch {
			if _, ok := s.pending[k]; !ok {
				s.pending[k] = c
			}
		}
		s.mu.Unlock()
		return err
	}
	if changed {
		s.changed()
	}
	return nil
}

func periodTotals(r *store.ReadTx, customerID, period string) (req, byt uint64, err error) {
	var a, b int64
	err = r.QueryRow(`SELECT COALESCE(SUM(requests), 0), COALESCE(SUM(bytes), 0) FROM tenancy_usage
WHERE customer_id = ? AND period = ?`, customerID, period).Scan(&a, &b)
	if err != nil {
		return 0, 0, store.DBError(r.Context(), err, "sum usage")
	}
	return uint64(a), uint64(b), nil
}

func quotaEvent(typ string, c apiv1.Customer, data map[string]any) apiv1.Event {
	d, _ := json.Marshal(data)
	return apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: systemActor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceCustomer, ID: c.ID}, Data: d}
}

// evaluate compares c's usage in the current period with its quota and
// records transitions in tenancy_quota with an audit event:
// customer.quota_exceeded (also when the action changes while over) and
// customer.quota_cleared (new period, raised quota). reason labels a
// clear caused by a customer write. It reports whether enforcement
// changed.
func evaluate(tx *store.Tx, c apiv1.Customer, reason string) (bool, error) {
	now := tx.Now()
	period, _, _ := apiv1.UsagePeriod(now)
	req, byt, err := periodTotals(&tx.ReadTx, c.ID, period)
	if err != nil {
		return false, err
	}
	var (
		rowPeriod string
		at        int64
		enforced  int
	)
	err = tx.QueryRow(`SELECT period, exceeded_at, enforced FROM tenancy_quota WHERE customer_id = ?`, c.ID).Scan(&rowPeriod, &at, &enforced)
	have := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, store.DBError(tx.Context(), err, "read quota")
	}
	over := c.Quota.Exceeded(req, byt)
	enforce := 0
	if over && c.Quota.Action == apiv1.QuotaSuspend {
		enforce = 1
	}
	data := map[string]any{"period": period, "requests": req, "bytes": byt,
		"quota_requests": c.Quota.Requests, "quota_bytes": c.Quota.Bytes, "action": c.Quota.Action}
	switch {
	case over && (!have || rowPeriod != period || enforced != enforce):
		first := store.Nanos(now)
		if have && rowPeriod == period {
			first = at
		}
		if _, err := tx.Exec(`INSERT INTO tenancy_quota (customer_id, period, exceeded_at, enforced) VALUES (?, ?, ?, ?)
ON CONFLICT (customer_id) DO UPDATE SET period = excluded.period, exceeded_at = excluded.exceeded_at, enforced = excluded.enforced`,
			c.ID, period, first, enforce); err != nil {
			return false, err
		}
		data["suspended"] = enforce == 1
		if _, err := tx.Append(quotaEvent("customer.quota_exceeded", c, data)); err != nil {
			return false, err
		}
		return enforced != enforce || !have, nil
	case !over && have:
		if _, err := tx.Exec(`DELETE FROM tenancy_quota WHERE customer_id = ?`, c.ID); err != nil {
			return false, err
		}
		if rowPeriod != period {
			reason = "period_ended"
		} else if reason == "" {
			reason = "quota_changed"
		}
		data["reason"], data["previous_period"] = reason, rowPeriod
		if _, err := tx.Append(quotaEvent("customer.quota_cleared", c, data)); err != nil {
			return false, err
		}
		return enforced == 1, nil
	}
	return false, nil
}

// usageFor fills c's live state and current-period usage.
func usageFor(r *store.ReadTx, c *apiv1.Customer, now time.Time) error {
	period, start, end := apiv1.UsagePeriod(now)
	req, byt, err := periodTotals(r, c.ID, period)
	if err != nil {
		return err
	}
	u := &apiv1.CustomerUsage{Schema: apiv1.SchemaCustomerUsage, CustomerID: c.ID, Period: period, Start: start, End: end,
		Requests: req, Bytes: byt}
	var (
		rowPeriod string
		at        int64
		enforced  int
	)
	err = r.QueryRow(`SELECT period, exceeded_at, enforced FROM tenancy_quota WHERE customer_id = ?`, c.ID).Scan(&rowPeriod, &at, &enforced)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return store.DBError(r.Context(), err, "read quota")
	}
	c.State = apiv1.CustomerActive
	if err == nil {
		if rowPeriod == period {
			t := store.FromNanos(at)
			u.ExceededAt = &t
		}
		if enforced == 1 {
			c.State = apiv1.CustomerOverQuota
		}
	}
	if c.Suspended {
		c.State = apiv1.CustomerSuspended
	}
	c.Usage = u
	return nil
}

// Usage returns customer id's usage in period ("" = current), broken down
// by service.
func (s *Service) Usage(ctx context.Context, id, period string) (apiv1.CustomerUsage, error) {
	if err := validID(id); err != nil {
		return apiv1.CustomerUsage{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CustomerUsage{}, err
	}
	var start, end time.Time
	if period == "" {
		period, start, end = apiv1.UsagePeriod(s.now())
	} else if start, end, err = apiv1.ParseUsagePeriod(period); err != nil {
		return apiv1.CustomerUsage{}, err
	}
	u := apiv1.CustomerUsage{Schema: apiv1.SchemaCustomerUsage, CustomerID: id, Period: period, Start: start, End: end,
		Services: []apiv1.ServiceUsage{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadCustomer(r, id); err != nil {
			return err
		}
		rows, err := r.Query(`SELECT service_id, requests, bytes FROM tenancy_usage WHERE customer_id = ? AND period = ?
ORDER BY service_id`, id, period)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				su   apiv1.ServiceUsage
				a, b int64
			)
			if err := rows.Scan(&su.ServiceID, &a, &b); err != nil {
				return store.DBError(ctx, err, "scan usage")
			}
			su.Requests, su.Bytes = uint64(a), uint64(b)
			u.Requests += su.Requests
			u.Bytes += su.Bytes
			u.Services = append(u.Services, su)
		}
		if err := rows.Err(); err != nil {
			return store.DBError(ctx, err, "scan usage")
		}
		var (
			rowPeriod string
			at        int64
		)
		err = r.QueryRow(`SELECT period, exceeded_at FROM tenancy_quota WHERE customer_id = ?`, id).Scan(&rowPeriod, &at)
		if err == nil && rowPeriod == period {
			t := store.FromNanos(at)
			u.ExceededAt = &t
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return store.DBError(ctx, err, "read quota")
		}
		return nil
	})
	return u, err
}
