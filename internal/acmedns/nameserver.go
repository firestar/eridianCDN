package acmedns

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	apiv1 "eridian/api/v1"
)

// Address records of automatic nameserver names at DNS providers (contract
// v50, owner nameserver). internal/dnshost decides what is written and
// keeps the ownership rows (dns_nameserver_records); it reads with
// ReadRecordSet and writes here, always against the version it read.

// WriteNameserverSet makes name's typ (A or AAAA) set in zone of DNS
// provider id values at ttl seconds (no values: delete it). version is the
// set's version as just read ("": it must not exist): a set that changed
// since is left alone with revision_mismatch, so a record someone else
// wrote meanwhile is never replaced. Records are never proxied: resolvers
// must reach the nameserver itself.
func (s *Service) WriteNameserverSet(ctx context.Context, id, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error {
	if typ != apiv1.RecordA && typ != apiv1.RecordAAAA {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "record type %q is not A or AAAA", typ).WithField("type")
	}
	vs := normalizeAddrs(values)
	for _, v := range vs {
		ip, err := netip.ParseAddr(v)
		if err != nil || (typ == apiv1.RecordA) != ip.Is4() {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is not a %s value", v, typ)
		}
	}
	p, api, z, err := s.records(ctx, id, zone)
	if err != nil {
		return err
	}
	rel, err := apiv1.NormalizeRecordName(name, z.Name)
	if err != nil {
		return err.(*apiv1.Error).WithField("name")
	}
	abs := apiv1.AbsoluteName(rel, z.Name)
	now, err := api.readSet(ctx, z, abs, string(typ))
	if err != nil {
		return provErr(err)
	}
	if (now == nil) != (version == "") || (now != nil && setVersion(now.fp) != version) {
		return errChanged
	}
	if now != nil && now.ReadOnly != "" {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s is read-only: %s", abs, typ, now.ReadOnly)
	}
	var want *provSet
	if len(vs) > 0 {
		t, _ := api.ttlFor(ttl, false)
		want = &provSet{Name: abs, Type: string(typ), TTL: t, Values: vs}
		if p.Kind == apiv1.DNSCloudflare {
			off := false
			want.Proxied = &off
		}
	}
	if now == nil && want == nil {
		return nil
	}
	if err := api.writeSet(ctx, z, now, want); err != nil {
		return provErr(err)
	}
	s.log.Info("nameserver address record set", "provider", id, "zone", z.Name, "name", abs, "type", typ, "values", len(vs))
	return nil
}

// checkNotNameserver refuses to let managed zone DNS write a set that is
// kept for a nameserver name.
func (s *Service) checkNotNameserver(ctx context.Context, id, name, typ string) error {
	own, err := s.ownersOf(ctx, id)
	if err != nil {
		return err
	}
	name = apiv1.NormalizeDomain(name)
	if node, ok := own.ns[name+"/"+typ]; ok {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s is the address of the nameserver on server %s; use another host name for the zone", name, typ, node).
			WithDetail("owner", string(apiv1.OwnerNameserver)).WithDetail("owner_ref", node)
	}
	return nil
}

// ownedImportNote is the import warning of a set Eridian keeps at the
// provider ("": an ordinary record).
func ownedImportNote(rs apiv1.DNSRecordSet, title string) string {
	if !slices.Contains([]apiv1.RecordOwner{apiv1.OwnerZone, apiv1.OwnerNameserver, apiv1.OwnerService}, rs.Owner) {
		return ""
	}
	what := "managed DNS of zone "
	switch rs.Owner {
	case apiv1.OwnerNameserver:
		what = "the nameserver name of server "
	case apiv1.OwnerService:
		what = "managed DNS of site service "
	}
	return fmt.Sprintf("%s%s keeps this record at %s; it is imported as an ordinary record", what, rs.OwnerRef, title)
}
