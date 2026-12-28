package clustersettings

import (
	"context"
	"encoding/json"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// Keys with SettingKey.Ref (contract v50) hold the ID of a resource: it
// must exist when the document is stored, in the same transaction, and the
// resource's own delete refuses while the setting names it
// (dnshost.DomainUsers for the nameserver domain).

// maxAutoNameLen is the longest "ns<number>." in front of the domain.
var maxAutoNameLen = len(apiv1.AutoNameserverName(apiv1.MaxNameserverNumber, ""))

// checkResourceRef verifies the value of key k with Ref set ("": none).
func checkResourceRef(r *store.ReadTx, k apiv1.SettingKey, raw json.RawMessage) error {
	id := ""
	_ = json.Unmarshal(raw, &id)
	if id == "" {
		return nil
	}
	bad := func(format string, a ...any) error {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, format, a...).WithField("values." + k.Key)
	}
	switch k.Ref {
	case apiv1.SettingRefDNSDomain:
		res, err := r.Get(apiv1.ResourceDNSDomain, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return bad("DNS domain %s does not exist; add it under DNS > Domains first", id)
		}
		if err != nil {
			return err
		}
		var d apiv1.DNSDomain
		if err := json.Unmarshal(res.Data, &d); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode dns domain")
		}
		if len(d.Name)+maxAutoNameLen > apiv1.MaxDNSNameLen {
			return bad("%s is too long for names such as ns1.%s", d.Name, d.Name)
		}
		return nil
	}
	return bad("unknown reference kind %q", k.Ref)
}

// SetNameserverCheck sets what says how storing dns.nameserver_domain = id
// renames nameservers ("": it does not): dnshost.NameserverDomainWarning,
// the computation of the refusal that asks for the confirmation. Validate
// shows it as a warning. Call it before serving; without it there is none.
func (s *Service) SetNameserverCheck(fn func(ctx context.Context, r *store.ReadTx, id string) (string, error)) {
	s.nameserverCheck = fn
}

// checkResourceRefs lists the problems of every Ref value and, when there
// are none, what a new nameserver domain does to the servers named so far
// (Validate).
func (s *Service) checkResourceRefs(ctx context.Context, r *store.ReadTx, next map[string]json.RawMessage) (errs, warns []apiv1.SettingsProblem, err error) {
	for _, k := range s.opts.Keys {
		raw, ok := next[k.Key]
		if k.Ref == "" || !ok {
			continue
		}
		if err := checkResourceRef(r, k, raw); err != nil {
			e, ok := err.(*apiv1.Error)
			if !ok || e.Code != apiv1.CodeInvalidArgument {
				return nil, nil, err
			}
			errs = append(errs, apiv1.SettingsProblem{Field: e.Field, Message: e.Message})
		}
	}
	if len(errs) > 0 || s.nameserverCheck == nil {
		return errs, nil, nil
	}
	msg, err := s.nameserverCheck(ctx, r, nsauto.ValueDomainID(next))
	if err != nil {
		return nil, nil, err
	}
	if msg != "" {
		warns = append(warns, apiv1.SettingsProblem{Field: "values." + apiv1.SettingDNSNameserverDomain, Message: msg})
	}
	return nil, warns, nil
}

// checkDNSEdit requires dns.edit besides cluster.edit to change the value
// of dns.nameserver_domain: it renames nameservers and writes DNS records
// (contract v50). Calls without a principal (the controller itself) are not
// checked.
func checkDNSEdit(ctx context.Context, cur, next map[string]json.RawMessage) error {
	if nsauto.ValueDomainID(cur) == nsauto.ValueDomainID(next) {
		return nil
	}
	if p, ok := auth.PrincipalFrom(ctx); ok && !p.Can(auth.PermDNSEdit) {
		return p.Denied(auth.PermDNSEdit).WithField("values." + apiv1.SettingDNSNameserverDomain)
	}
	return nil
}
