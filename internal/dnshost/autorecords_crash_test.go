package dnshost

import (
	"context"
	"testing"

	apiv1 "eridian/api/v1"
)

type writeFn = func(ctx context.Context, providerID, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error

// providerWrites puts wrap around every write to the DNS provider.
func (f *providerFixture) providerWrites(wrap func(next writeFn) writeFn) {
	p := f.svc.opts.Providers.(ProviderFuncs)
	p.WriteNameserver = wrap(f.acme.WriteNameserverSet)
	f.svc.opts.Providers = p
}

// crash runs one pass in which the controller dies right after (or, with
// before, right before) its first write to the provider, then starts a new
// controller on the same database.
func (f *providerFixture) crash(before bool, pass func()) {
	f.t.Helper()
	f.providerWrites(func(next writeFn) writeFn {
		return func(ctx context.Context, id, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error {
			if !before {
				if err := next(ctx, id, zone, name, typ, values, ttl, version); err != nil {
					f.t.Fatal(err)
				}
			}
			panic("crash")
		}
	})
	died := func() (died bool) {
		defer func() { died = recover() != nil }()
		pass()
		return false
	}()
	if !died {
		f.t.Fatal("nothing was written to the provider")
	}
	providers := f.svc.opts.Providers
	f.svc = f.newService()
	f.svc.opts.Providers = providers
	f.providerWrites(func(next writeFn) writeFn { return next })
}

func (f *providerFixture) pass() {
	_ = f.svc.Refresh(f.ctx)
	_ = f.svc.SyncNameRecords(f.ctx)
}

// TestProviderCrashAfterWrite: a record the controller wrote right before
// it died is its own afterwards, not one that "was there before".
func TestProviderCrashAfterWrite(t *testing.T) {
	setup := func(t *testing.T) (*providerFixture, apiv1.NodeIdentity) {
		f := newProviderFixture(t, apiv1.DNSCloudflare)
		a := f.server("a", f.sfo, "192.0.2.1", "", nsf)
		f.nameserverDomain(f.dom.ID)
		return f, a
	}
	gone := func(f *providerFixture) {
		f.t.Helper()
		f.nameserverDomain("")
		f.sync()
		f.at("ns1.example.com", "A")
		if n := f.count("dns_nameserver_records"); n != 0 {
			f.t.Fatalf("%d rows left", n)
		}
	}
	t.Run("created", func(t *testing.T) {
		f, a := setup(t)
		f.crash(false, f.pass)
		f.at("ns1.example.com", "A", "192.0.2.1")
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
		gone(f)
	})
	t.Run("created, not needed after the restart", func(t *testing.T) {
		f, _ := setup(t)
		f.crash(false, f.pass)
		gone(f)
	})
	t.Run("created, the server moved meanwhile", func(t *testing.T) {
		f, a := setup(t)
		f.crash(false, f.pass)
		f.address(a.ID, "192.0.2.11")
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
		f.at("ns1.example.com", "A", "192.0.2.11")
		gone(f)
	})
	t.Run("taken over", func(t *testing.T) {
		f, a := setup(t)
		f.dns.SetRecord("ns1.example.com", "A", 300, "203.0.113.7")
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordClash)
		f.crash(false, func() { _, _ = f.svc.TakeOver(f.ctx, owner, a.ID) })
		f.at("ns1.example.com", "A", "192.0.2.1")
		f.sync()
		gone(f)
	})
	t.Run("updated, not needed after the restart", func(t *testing.T) {
		f, a := setup(t)
		f.sync()
		f.address(a.ID, "192.0.2.11")
		f.crash(false, f.pass)
		f.at("ns1.example.com", "A", "192.0.2.11")
		gone(f)
	})
	// The write never happened: what someone made by hand stays theirs.
	t.Run("died before the write", func(t *testing.T) {
		f, a := setup(t)
		f.crash(true, f.pass)
		f.at("ns1.example.com", "A")
		f.dns.SetRecord("ns1.example.com", "A", 300, "203.0.113.7")
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordClash)
		f.nameserverDomain("")
		f.sync()
		f.at("ns1.example.com", "A", "203.0.113.7")
	})
	t.Run("refused by the provider, then made by hand", func(t *testing.T) {
		f, a := setup(t)
		f.dns.DenyWrites(true)
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordError)
		f.dns.DenyWrites(false)
		f.dns.SetRecord("ns1.example.com", "A", 300, "192.0.2.1")
		f.advance(apiv1.ZoneDNSInterval)
		f.sync()
		f.want(a.ID, "ns1.example.com", apiv1.NameSourceAuto, 1, apiv1.NSRecordInSync)
		f.nameserverDomain("")
		f.sync()
		f.at("ns1.example.com", "A", "192.0.2.1")
	})
}
