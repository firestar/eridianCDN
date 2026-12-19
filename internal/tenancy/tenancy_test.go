package tenancy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/backup"
	"meridian/internal/enroll"
	"meridian/internal/store"
)

var actor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	clk   *clock
	st    *store.Store
	ten   *Service
	share string
	notes int
}

func newFixture(t *testing.T, path string) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), clk: &clock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}}
	f.open(path)
	f.share = apiv1.NewID(apiv1.PrefixShare)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		sh := apiv1.Share{Schema: apiv1.SchemaShare, ID: f.share, Name: "web", Policy: apiv1.DefaultSharePolicy(), Revision: 1}
		_, err := tx.Create(apiv1.ResourceShare, sh.ID, mustJSON(sh), store.Change{Actor: actor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) open(path string) {
	st, err := store.Open(f.ctx, path, store.Options{Now: f.clk.now})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { st.Close() })
	f.st = st
	f.ten = New(auth.Static(st), Options{Now: f.clk.now, Changed: func() { f.notes++ }})
}

func (f *fixture) customer(domain string, q apiv1.CustomerQuota) apiv1.Customer {
	f.t.Helper()
	c, err := f.ten.CreateCustomer(f.ctx, actor, apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: domain,
		Email: "ops@" + domain, Domains: []string{domain}, ShareIDs: []string{f.share}, Quota: q})
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// service writes an owned service directly (publish is tested elsewhere).
func (f *fixture) service(c apiv1.Customer, host string) string {
	f.t.Helper()
	sv := apiv1.Service{Schema: apiv1.SchemaService, ID: apiv1.NewID(apiv1.PrefixService), Name: "svc", Domains: []string{host},
		PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: f.share},
		PolicyTTLSeconds: apiv1.DefaultPolicyTTL, CustomerID: c.ID, Revision: 1}
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		if err := CheckService(&tx.ReadTx, &sv); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceService, sv.ID, mustJSON(sv), store.Change{Actor: actor})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return sv.ID
}

func (f *fixture) report(node, boot, svc string, req, byt uint64) {
	f.ten.Record(node, boot, []apiv1.ServiceUsage{{ServiceID: svc, Requests: req, Bytes: byt}})
}

func (f *fixture) flush() {
	f.t.Helper()
	if err := f.ten.Flush(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) usage(id string) apiv1.CustomerUsage {
	f.t.Helper()
	u, err := f.ten.Usage(f.ctx, id, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return u
}

func (f *fixture) blocked() map[string]apiv1.SuspensionReason {
	f.t.Helper()
	var b map[string]apiv1.SuspensionReason
	if err := f.st.View(f.ctx, func(r *store.ReadTx) (err error) { b, err = Blocked(r); return err }); err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) events(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

// TestMeteringIsIdempotent: cumulative counters per agent boot are added
// once, however often or out of order they arrive; restarts and several
// edges add up.
func TestMeteringIsIdempotent(t *testing.T) {
	f := newFixture(t, filepath.Join(t.TempDir(), "m.db"))
	c := f.customer("example.com", apiv1.CustomerQuota{})
	svc := f.service(c, "cdn.example.com")
	f.report("node_a", "boot-one-1", svc, 10, 1000)
	f.report("node_a", "boot-one-1", svc, 10, 1000)
	f.flush()
	f.report("node_a", "boot-one-1", svc, 10, 1000) // retried heartbeat
	f.flush()
	if u := f.usage(c.ID); u.Requests != 10 || u.Bytes != 1000 {
		t.Fatalf("after repeats: %+v", u)
	}
	f.report("node_a", "boot-one-1", svc, 15, 1500)
	f.report("node_a", "boot-one-1", svc, 12, 1200) // older, reordered
	f.flush()
	if u := f.usage(c.ID); u.Requests != 15 {
		t.Fatalf("after reorder: %+v", u)
	}
	f.report("node_a", "boot-two-2", svc, 3, 300) // agent restarted
	f.report("node_b", "boot-xyz-9", svc, 5, 500) // second edge
	f.flush()
	u := f.usage(c.ID)
	if u.Requests != 23 || u.Bytes != 2300 || len(u.Services) != 1 || u.Services[0].ServiceID != svc || u.ExceededAt != nil {
		t.Fatalf("totals: %+v", u)
	}
	// Unowned or deleted services are metered without a customer.
	f.report("node_a", "boot-two-2", apiv1.NewID(apiv1.PrefixService), 7, 7)
	f.flush()
	if u := f.usage(c.ID); u.Requests != 23 {
		t.Fatalf("foreign usage attributed: %+v", u)
	}
	// A previous period stays queryable.
	if _, err := f.ten.Usage(f.ctx, c.ID, "2026-11"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ten.Usage(f.ctx, c.ID, "2026-1"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad period: %v", err)
	}
}

// TestQuotaActions: action suspend blocks the customer once over quota
// and until the period ends or the quota is raised; advisory only
// records; operator suspension takes precedence.
func TestQuotaActions(t *testing.T) {
	f := newFixture(t, filepath.Join(t.TempDir(), "q.db"))
	hard := f.customer("hard.test", apiv1.CustomerQuota{Requests: 10, Action: apiv1.QuotaSuspend})
	soft := f.customer("soft.test", apiv1.CustomerQuota{Bytes: 100})
	hs, ss := f.service(hard, "cdn.hard.test"), f.service(soft, "cdn.soft.test")

	f.report("n1", "boot-0001", hs, 10, 10)
	f.report("n1", "boot-0001", ss, 1, 101)
	f.flush()
	if b := f.blocked(); len(b) != 0 {
		t.Fatalf("at quota (not over) blocked: %v", b)
	}
	if u := f.usage(soft.ID); u.ExceededAt == nil {
		t.Fatal("advisory overage not recorded")
	}
	notes := f.notes
	f.report("n1", "boot-0001", hs, 11, 11)
	f.flush()
	if b := f.blocked(); b[hard.ID] != apiv1.SuspendedOverQuota || len(b) != 1 {
		t.Fatalf("blocked: %v", b)
	}
	if f.notes == notes {
		t.Fatal("snapshots not notified")
	}
	if c, _ := f.ten.GetCustomer(f.ctx, hard.ID); c.State != apiv1.CustomerOverQuota || c.Usage.Requests != 11 {
		t.Fatalf("state: %+v", c)
	}
	if c, _ := f.ten.GetCustomer(f.ctx, soft.ID); c.State != apiv1.CustomerActive {
		t.Fatalf("advisory state: %+v", c)
	}
	// Operator suspension shows first and survives quota changes.
	hard, err := f.ten.SetSuspension(f.ctx, actor, hard.ID, hard.Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true})
	if err != nil || hard.State != apiv1.CustomerSuspended || f.blocked()[hard.ID] != apiv1.SuspendedByOperator {
		t.Fatalf("operator suspension: %+v %v", hard, err)
	}
	if hard, err = f.ten.SetSuspension(f.ctx, actor, hard.ID, hard.Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension}); err != nil {
		t.Fatal(err)
	}
	if f.blocked()[hard.ID] != apiv1.SuspendedOverQuota {
		t.Fatal("quota suspension lost on resume")
	}
	// Switching to advisory lifts enforcement but keeps the overage.
	req := apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: hard.Name, Email: hard.Email, Domains: hard.Domains,
		ShareIDs: hard.ShareIDs, Quota: apiv1.CustomerQuota{Requests: 10, Action: apiv1.QuotaAdvisory}}
	if hard, err = f.ten.UpdateCustomer(f.ctx, actor, hard.ID, hard.Revision, req); err != nil || hard.State != apiv1.CustomerActive || hard.Usage.ExceededAt == nil {
		t.Fatalf("advisory: %+v %v", hard, err)
	}
	req.Quota.Action = apiv1.QuotaSuspend
	if hard, err = f.ten.UpdateCustomer(f.ctx, actor, hard.ID, hard.Revision, req); err != nil || hard.State != apiv1.CustomerOverQuota {
		t.Fatalf("back to suspend: %+v %v", hard, err)
	}
	// A new month clears it.
	f.clk.set(time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC))
	f.flush()
	if b := f.blocked(); len(b) != 0 {
		t.Fatalf("blocked after rollover: %v", b)
	}
	cleared := f.events("customer.quota_cleared")
	if len(cleared) == 0 {
		t.Fatal("no quota_cleared event")
	}
	var data map[string]any
	json.Unmarshal(cleared[len(cleared)-1].Data, &data)
	if data["reason"] != "period_ended" {
		t.Fatalf("clear reason: %v", data)
	}
	if u := f.usage(hard.ID); u.Period != "2027-01" || u.Requests != 0 {
		t.Fatalf("new period usage: %+v", u)
	}
	// Exceeded again in the new period, then raised.
	f.report("n1", "boot-0001", hs, 30, 30)
	f.flush()
	if f.blocked()[hard.ID] != apiv1.SuspendedOverQuota {
		t.Fatal("not suspended in new period")
	}
	req.Quota.Requests = 1000
	if hard, err = f.ten.UpdateCustomer(f.ctx, actor, hard.ID, hard.Revision, req); err != nil || hard.State != apiv1.CustomerActive {
		t.Fatalf("raised: %+v %v", hard, err)
	}
	if len(f.events("customer.quota_exceeded")) < 3 {
		t.Fatal("quota_exceeded events missing")
	}
}

// TestOwnershipChecks covers claims and links at the tenancy layer.
func TestOwnershipChecks(t *testing.T) {
	f := newFixture(t, filepath.Join(t.TempDir(), "o.db"))
	a := f.customer("a.test", apiv1.CustomerQuota{})
	f.customer("b.test", apiv1.CustomerQuota{})
	svc := f.service(a, "www.a.test")
	check := func(sv apiv1.Service) error {
		return f.st.View(f.ctx, func(r *store.ReadTx) error { return CheckService(r, &sv) })
	}
	base := apiv1.Service{Domains: []string{"cdn.a.test"}, Origin: apiv1.ServiceOrigin{ShareID: f.share}}
	unowned := base
	if err := check(unowned); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unowned on claimed domain: %v", err)
	}
	unowned.Domains = []string{"free.example"}
	if err := check(unowned); err != nil {
		t.Fatalf("unowned unclaimed: %v", err)
	}
	owned := base
	owned.CustomerID = a.ID
	if err := check(owned); err != nil {
		t.Fatal(err)
	}
	owned.Domains = []string{"cdn.b.test"}
	if err := check(owned); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("foreign claim: %v", err)
	}
	// Claiming a domain an unowned or foreign service uses is refused.
	if _, err := f.ten.CreateCustomer(f.ctx, actor, apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "c",
		Email: "ops@c.test", Domains: []string{"www.a.test"}}); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("overlap: %v", err)
	}
	// Unlinking a share an owned service publishes is refused.
	if _, err := f.ten.UpdateCustomer(f.ctx, actor, a.ID, a.Revision, apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest,
		Name: a.Name, Email: a.Email, Domains: a.Domains}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unlink: %v", err)
	}
	if err := f.ten.DeleteCustomer(f.ctx, actor, a.ID, a.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete owner of %s: %v", svc, err)
	}
	if err := f.ten.DeleteCustomer(f.ctx, actor, a.ID, a.Revision+1); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale delete: %v", err)
	}
}

// TestRestoreKeepsTenancy: customers, ownership, suspension and usage come
// back from a backup; usage the restored database lost is recounted from
// the edges' cumulative counters, so nothing is lost.
func TestRestoreKeepsTenancy(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(backup.ControllerDir(src), 0o700); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, store.Path(src))
	if _, err := enroll.LoadOrCreateCA(filepath.Join(backup.ControllerDir(src), "ca"), time.Now()); err != nil {
		t.Fatal(err)
	}
	c := f.customer("restore.test", apiv1.CustomerQuota{Requests: 1000, Action: apiv1.QuotaSuspend})
	svc := f.service(c, "cdn.restore.test")
	f.report("edge1", "boot-keep-1", svc, 10, 100)
	f.flush()
	c, err := f.ten.SetSuspension(f.ctx, actor, c.ID, c.Revision, apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: true, Reason: "audit"})
	if err != nil {
		t.Fatal(err)
	}
	const pass = "correct horse battery staple"
	archive := filepath.Join(t.TempDir(), "t"+backup.Extension)
	if _, err := backup.CreateFile(f.ctx, archive, backup.CreateOptions{DataDir: src, Passphrase: pass}); err != nil {
		t.Fatal(err)
	}
	// Work after the backup: more usage.
	f.report("edge1", "boot-keep-1", svc, 25, 250)
	f.flush()
	if u := f.usage(c.ID); u.Requests != 25 {
		t.Fatalf("before restore: %+v", u)
	}
	f.st.Close()

	dst := t.TempDir()
	if _, err := backup.Restore(f.ctx, archive, backup.RestoreOptions{DataDir: dst, Passphrase: pass}); err != nil {
		t.Fatal(err)
	}
	f.open(store.Path(dst))
	got, err := f.ten.GetCustomer(f.ctx, c.ID)
	if err != nil || got.State != apiv1.CustomerSuspended || got.SuspendReason != "audit" || got.Domains[0] != "restore.test" ||
		got.Usage.Requests != 10 {
		t.Fatalf("restored customer: %+v %v", got, err)
	}
	if f.blocked()[c.ID] != apiv1.SuspendedByOperator {
		t.Fatal("suspension lost in restore")
	}
	var sv apiv1.Service
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceService, svc)
		if err == nil {
			err = json.Unmarshal(res.Data, &sv)
		}
		return err
	}); err != nil || sv.CustomerID != c.ID {
		t.Fatalf("ownership lost: %+v %v", sv, err)
	}
	// The edge reports its counters again: the post-backup usage returns.
	f.report("edge1", "boot-keep-1", svc, 25, 250)
	f.flush()
	if u := f.usage(c.ID); u.Requests != 25 || u.Bytes != 250 {
		t.Fatalf("after restore and report: %+v", u)
	}
}
