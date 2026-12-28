package dnshost

import (
	"context"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
)

// Import previews an import into domain id: the answer's change_set (kind
// import) makes the domain hold the source's sets; mode replace also
// deletes the editable sets the source lacks. Owned and derived sets are
// never touched. Nothing is written.
func (s *Service) Import(ctx context.Context, id string, req apiv1.DNSImportRequest) (apiv1.DNSChangePreview, error) {
	if err := req.Validate(); err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	st, err := s.view(ctx, id)
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	var (
		src      []apiv1.DNSRecordSet
		skipped  []apiv1.DNSWarning
		problems []apiv1.DNSProblem
		warnings []apiv1.DNSWarning
	)
	switch req.Source {
	case apiv1.ImportZoneFile:
		p := parseZoneFile(req.Content, st.dom.Name, st.hosted())
		src, skipped = p.sets, p.skipped
		for _, e := range p.errs {
			problems = append(problems, e.problem())
		}
	case apiv1.ImportProvider:
		if s.opts.Providers == nil {
			return apiv1.DNSChangePreview{}, apiv1.NewError(apiv1.CodeUnavailable, "reading records from DNS providers is not available in this build")
		}
		if st.hosted() {
			// The adapters convert for a hosted domain (proxied, flattened
			// apex CNAME, provider NS/SOA, other types) with the warnings.
			sets, sk, ws, err := s.opts.Providers.ImportFromProvider(ctx, req.ProviderID, st.dom.Name)
			if err != nil {
				return apiv1.DNSChangePreview{}, err
			}
			src, skipped, warnings = sets, sk, ws
			if ds, err := s.dsAtParent(ctx, st.dom.Name); err == nil && ds {
				warnings = append(warnings, warn(apiv1.WarnDNSSECAtParent, "", "", "the parent zone has DS records for %s: Eridian does not sign, so remove them at the registrar before delegating, or resolution breaks", st.dom.Name))
			}
		} else {
			sets, err := s.opts.Providers.ListRecordSets(ctx, req.ProviderID, st.dom.Name)
			if err != nil {
				return apiv1.DNSChangePreview{}, err
			}
			src, skipped, warnings = fromProvider(sets, st.dom.Name, false)
		}
	}
	mode := req.Mode
	if mode == "" {
		mode = apiv1.ImportMerge
	}
	cs := apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: st.dom.Revision, Kind: apiv1.ChangeKindImport, Comment: "import (" + string(req.Source) + ")"}
	cur := map[string]apiv1.DNSRecordSet{}
	for _, rs := range st.cur {
		cur[rs.Key()] = rs
	}
	sys := map[string]bool{}
	if st.hosted() {
		for _, rs := range systemSets(st.dom, st.ts) {
			sys[rs.Key()] = true
		}
	}
	kept := keptNames(st)
	inSrc := map[string]bool{}
	for _, rs := range src {
		key := rs.Key()
		inSrc[key] = true
		if sys[key] || kept[rs.Name] && holdsName(rs.Type) {
			skipped = append(skipped, warn(apiv1.WarnApexNSReplaced, rs.Name, rs.Type, "%s %s is the address of one of the domain's nameservers; it follows the server", rs.Name, rs.Type))
			continue
		}
		if st.hosted() && rs.TTL == st.dom.EffectiveTTL() {
			rs.TTL = 0 // the domain default: export then import is a no-op
		}
		before, has := cur[key]
		if has && !ownerOf(before).Editable() {
			skipped = append(skipped, warn(apiv1.WarnOwnedRecord, rs.Name, rs.Type, "%s %s is kept by %s %s; not imported", rs.Name, rs.Type, ownerNoun(before.Owner), before.OwnerRef))
			continue
		}
		if has && before.ReadOnly {
			continue
		}
		if has && st.hosted() && canonical(rs).Version == before.Version {
			continue // unchanged
		}
		if has && !st.hosted() && sameProviderSet(before, rs) {
			continue
		}
		ch := apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: rs.Name, Type: rs.Type, TTL: rs.TTL, Values: rs.Values, Proxied: rs.Proxied}
		if has {
			ch.Version = before.Version
		}
		cs.Changes = append(cs.Changes, ch)
	}
	if mode == apiv1.ImportReplace {
		for _, rs := range st.cur {
			if inSrc[rs.Key()] || !ownerOf(rs).Editable() || rs.ReadOnly {
				continue
			}
			cs.Changes = append(cs.Changes, apiv1.DNSChange{Op: apiv1.DNSDelete, Name: rs.Name, Type: rs.Type, Version: rs.Version})
		}
	}
	if len(cs.Changes) > apiv1.MaxDNSChanges {
		problems = append(problems, apiv1.DNSProblem{Field: "content", Code: apiv1.CodeInvalidArgument,
			Message: "the import changes more than 1000 record sets; split the file"})
	}
	var out apiv1.DNSChangePreview
	if len(cs.Changes) > 0 && len(cs.Changes) <= apiv1.MaxDNSChanges {
		if st.hosted() {
			out = s.preview(st, cs)
		} else if out, err = s.Preview(ctx, id, cs); err != nil {
			return apiv1.DNSChangePreview{}, err
		}
	} else {
		out = apiv1.DNSChangePreview{Schema: apiv1.SchemaDNSChangePreview, DomainID: st.dom.ID, Domain: st.dom.Name, Revision: st.dom.Revision,
			Serial: st.dom.Serial, Items: []apiv1.DNSChangeItem{}}
	}
	out.Problems = append(problems, out.Problems...)
	out.Warnings = append(out.Warnings, warnings...)
	out.Skipped = skipped
	out.ChangeSet = &cs
	return out, nil
}

// fromProvider turns a provider zone's sets into importable ones: proxied
// records import their real address (warning), a flattened apex CNAME
// becomes an ALIAS on hosted domains, the provider's apex NS and SOA and
// other types are skipped.
func fromProvider(sets []apiv1.DNSRecordSet, domain string, hosted bool) (out []apiv1.DNSRecordSet, skipped, warnings []apiv1.DNSWarning) {
	for _, rs := range sets {
		switch {
		case rs.Type == "SOA":
			skipped = append(skipped, warn(apiv1.WarnSOAIgnored, rs.Name, rs.Type, "the provider's SOA is replaced by the domain's"))
			continue
		case hosted && rs.Name == apiv1.ApexName && rs.Type == apiv1.RecordNS:
			skipped = append(skipped, warn(apiv1.WarnApexNSReplaced, rs.Name, rs.Type, "the provider's apex NS are replaced by the domain's nameservers"))
			continue
		case hosted && rs.Name == apiv1.ApexName && rs.Type == apiv1.RecordCNAME:
			rs.Type = apiv1.RecordALIAS
			rs.ReadOnly, rs.ReadOnlyReason = false, ""
			warnings = append(warnings, warn(apiv1.WarnApexCNAMEAsAlias, rs.Name, rs.Type, "the flattened apex CNAME becomes an ALIAS"))
		case !rs.Type.Valid() || (rs.ReadOnly && !hosted):
			skipped = append(skipped, warn(apiv1.WarnUnsupportedType, rs.Name, rs.Type, "type %s (or its options) cannot be imported", rs.Type))
			continue
		}
		if rs.Proxied != nil && *rs.Proxied {
			warnings = append(warnings, warn(apiv1.WarnProxiedExposesAddress, rs.Name, rs.Type, "%s was proxied by Cloudflare; importing it publishes its real address", rs.Name))
		}
		if hosted {
			rs.Proxied = nil
		}
		c := apiv1.DNSRecordSet{Name: rs.Name, Type: rs.Type, TTL: rs.TTL, Values: slices.Clone(rs.Values), Proxied: rs.Proxied}
		if c.TTL != 0 && c.TTL < apiv1.MinRecordTTL {
			c.TTL = apiv1.MinRecordTTL
		}
		if err := apiv1.NormalizeRecordSet(&c, domain, hosted); err != nil {
			skipped = append(skipped, warn(apiv1.WarnUnsupportedType, rs.Name, rs.Type, "%s", errMessage(err)))
			continue
		}
		out = append(out, c)
	}
	sortSets(out)
	return out, skipped, warnings
}

// ZoneFile exports domain id as a master file.
func (s *Service) ZoneFile(ctx context.Context, id string) (string, error) {
	list, err := s.Records(ctx, id, RecordQuery{})
	if err != nil {
		return "", err
	}
	dom, err := s.Get(ctx, id)
	if err != nil {
		return "", err
	}
	text := exportZone(&dom, list.Items, s.now())
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text, nil
}
