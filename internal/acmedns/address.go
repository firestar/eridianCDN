package acmedns

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
)

// Address records for managed zone DNS (v41, internal/dnsrecords): the
// controller reads and replaces whole A/AAAA record sets through the same
// providers and stored credentials DNS-01 uses.

// addressTarget is target() with the adapter's address record API.
func (s *Service) addressTarget(ctx context.Context, id, name, typ string) (addressAPI, zoneRef, error) {
	if typ != "A" && typ != "AAAA" {
		return nil, zoneRef{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "record type %q is not A or AAAA", typ).WithField("type")
	}
	_, api, z, err := s.target(ctx, id, name)
	if err != nil {
		return nil, zoneRef{}, err
	}
	aa, ok := api.(addressAPI)
	if !ok {
		return nil, zoneRef{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "this DNS provider kind cannot manage address records")
	}
	return aa, z, nil
}

// normalizeAddrs canonicalizes IP literals (other values are kept as
// returned), drops duplicates and sorts.
func normalizeAddrs(vs []string) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		v = strings.TrimSpace(v)
		if ip, err := netip.ParseAddr(v); err == nil {
			v = ip.Unmap().String()
		}
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// AddressRecords returns the values of name's typ ("A" or "AAAA") record
// set through DNS provider id, sorted (none: the set does not exist).
func (s *Service) AddressRecords(ctx context.Context, id, name, typ string) ([]string, error) {
	api, z, err := s.addressTarget(ctx, id, name, typ)
	if err != nil {
		return nil, err
	}
	vs, err := api.Records(ctx, z, apiv1.NormalizeDomain(name), typ)
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", typ, name, err)
	}
	return normalizeAddrs(vs), nil
}

// SetAddressRecords replaces name's typ record set through provider id
// with values at ttl seconds; empty values delete the set.
func (s *Service) SetAddressRecords(ctx context.Context, id, name, typ string, values []string, ttl int) error {
	api, z, err := s.addressTarget(ctx, id, name, typ)
	if err != nil {
		return err
	}
	vs := normalizeAddrs(values)
	for _, v := range vs {
		ip, err := netip.ParseAddr(v)
		if err != nil || (typ == "A") != ip.Is4() {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is not a %s value", v, typ)
		}
	}
	name = apiv1.NormalizeDomain(name)
	if err := api.SetRecords(ctx, z, name, typ, vs, ttl); err != nil {
		return fmt.Errorf("write %s %s: %w", typ, name, err)
	}
	s.log.Info("managed DNS record set", "provider", id, "name", name, "type", typ, "values", len(vs))
	return nil
}

// Covers reports whether name is in one of DNS provider id's zones (the
// longest zone match, as for DNS-01). False when the provider does not
// exist.
func (s *Service) Covers(ctx context.Context, id, name string) bool {
	p, err := s.Get(ctx, id)
	return err == nil && apiv1.ZoneFor(p.Zones, apiv1.NormalizeDomain(name)) != ""
}
