package publish

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Access rules (package E, contract sections 10.1 to 10.3): address lists
// and country lists, decided from the address of the connection only.

const (
	accessRulesBuilt  = true
	countryRulesBuilt = true
)

// Refusal reasons of the access rules.
const (
	reasonAddressDenied = "address_denied"
	reasonCountryDenied = "country_denied"
)

// noCountryDB is why a service with country rules is not served.
const noCountryDB = "this edge has not loaded the country database yet"

// accessSet are the access rules as compiled for one service.
type accessSet struct {
	deny, allow []netip.Prefix
	// countries are the listed countries, nil without a country list;
	// listed says what being on the list means, unknown what an address
	// without a country gets.
	countries       map[string]bool
	listed, unknown bool
}

func compileAccess(sv *apiv1.NodeService) (*accessSet, error) {
	a := sv.Access
	if a == nil {
		return nil, nil
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	set := &accessSet{}
	for _, l := range []struct {
		from []string
		to   *[]netip.Prefix
	}{{a.DenyIPs, &set.deny}, {a.AllowIPs, &set.allow}} {
		for _, s := range l.from {
			p, err := apiv1.ParseAccessIP(s)
			if err != nil {
				return nil, err
			}
			*l.to = append(*l.to, p)
		}
	}
	if a.Countries() {
		codes := a.DenyCountries
		if len(a.AllowCountries) > 0 {
			codes, set.listed = a.AllowCountries, true
		}
		set.countries = make(map[string]bool, len(codes))
		for _, c := range codes {
			set.countries[c] = true
		}
		set.unknown = a.UnknownCountry == apiv1.UnknownCountryAllow
	}
	return set, nil
}

// CountryDB is the loaded country database (geoip.Node).
type CountryDB interface {
	// Country is addr's country code, "" when the database has none for
	// it. loaded is false while there is no database to ask.
	Country(addr netip.Addr) (code string, loaded bool)
	// SHA256 is the loaded database, "" without one.
	SHA256() string
}

// accessDecision is what the access rules say about one address.
type accessDecision struct {
	reason  string // why it is refused; "": allowed
	country string // as looked up; "" when unknown or not needed
	noDB    bool   // a country is needed and there is no database: 503
}

func contains(l []netip.Prefix, a netip.Addr) bool {
	for i := range l {
		if l[i].Contains(a) {
			return true
		}
	}
	return false
}

// decide applies the rules in the order of contract section 10.1. addr is
// unmapped and without a zone (reqState.clientAddr); one that is not valid
// is refused, since no rule can be checked. db is asked only when the
// address lists do not decide.
func (s *accessSet) decide(addr netip.Addr, db CountryDB) accessDecision {
	if !addr.IsValid() || contains(s.deny, addr) {
		return accessDecision{reason: reasonAddressDenied}
	}
	if contains(s.allow, addr) {
		return accessDecision{}
	}
	if s.countries == nil {
		if len(s.allow) > 0 {
			return accessDecision{reason: reasonAddressDenied}
		}
		return accessDecision{}
	}
	if db == nil {
		return accessDecision{noDB: true}
	}
	code, loaded := db.Country(addr)
	if !loaded {
		return accessDecision{noDB: true}
	}
	ok := s.unknown
	if code != "" {
		ok = s.countries[code] == s.listed
	}
	if !ok {
		return accessDecision{reason: reasonCountryDenied, country: code}
	}
	return accessDecision{country: code}
}

// accessReady says why a service with access rules cannot be served now
// ("" = it can), such as a missing country database. It is part of the gate,
// so lookups choose another edge.
func (e *Edge) accessReady(rt *route) string {
	if rt.svc.Access.Countries() && (e.Countries == nil || e.Countries.SHA256() == "") {
		return noCountryDB
	}
	return ""
}

// checkAccess is step 9.
func (e *Edge) checkAccess(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if st.rt.svc.Access == nil {
		return false
	}
	set := st.rt.rules.access
	if set == nil { // not reached, the gate refuses broken settings; never serve unchecked
		e.refuse(w, st, reasonAddressDenied, "this address may not use this service")
		return true
	}
	switch d := set.decide(st.clientAddr(r), e.Countries); {
	case d.noDB: // the database went away after the gate
		st.reason = "not_serving"
		unavailable(w, noCountryDB)
	case d.reason == reasonCountryDenied:
		e.refuse(w, st, d.reason, "this service is not available in the country of this address")
	case d.reason != "":
		e.refuse(w, st, d.reason, "this address may not use this service")
	default:
		return false
	}
	return true
}

// ---- controller ----

// countryRecord is the controller's country database; the zero record: none
// downloaded.
func countryRecord(r *store.ReadTx) (apiv1.GeoIPRecord, error) {
	var rec apiv1.GeoIPRecord
	res, err := r.Get(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return rec, apiv1.Wrap(apiv1.CodeInternal, err, "decode geolocation database record")
	}
	return rec, nil
}

// clientAddressNote tells that every client behind a proxy looks the same.
func clientAddressNote(field string) apiv1.ValidationProblem {
	return problemf(apiv1.SeverityWarning, field, "client_address",
		"rules and limits use the address of the connection; if a load balancer or proxy stands in front of the servers, all clients share its address: do not use them there")
}

// typicalCountryDB is the size to expect before the first download.
const typicalCountryDB = 130 << 20

func previewAccess(in *previewInput) ([]apiv1.ValidationProblem, error) {
	a := in.next.Access
	if a == nil {
		return nil, nil
	}
	out := []apiv1.ValidationProblem{clientAddressNote("access")}
	if !a.Countries() || len(in.edges) == 0 {
		return out, nil
	}
	rec, err := countryRecord(in.r)
	if err != nil {
		return nil, err
	}
	size := rec.Size
	if size <= 0 {
		size = typicalCountryDB
	}
	total := size * int64(len(in.edges))
	p := problemf(apiv1.SeverityWarning, in.next.EdgeFeatureField(apiv1.FeatureCountryRules), "country_database_traffic",
		"%s need the country database (%s each); the controller sends %s in all for every new database, usually once a month. Country data has errors and VPNs avoid it. %s",
		servers(len(in.edges)), sizeText(size), sizeText(total), apiv1.GeoIPAttribution)
	p.Details["servers"], p.Details["database_bytes"] = strconv.Itoa(len(in.edges)), strconv.FormatInt(size, 10)
	p.Details["total_bytes"], p.Details["attribution"] = strconv.FormatInt(total, 10), apiv1.GeoIPAttribution
	return append(out, p), nil
}

func sizeText(n int64) string {
	switch {
	case n >= 1e9:
		return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + " GB"
	case n >= 1e6:
		return strconv.FormatInt((n+5e5)/1e6, 10) + " MB"
	}
	return "under 1 MB"
}

// countryProblems are the servers next is placed on that would refuse all
// its requests because they have no country database (section 10.3). For a
// server that has country rules of this service already the change makes
// nothing worse: a warning, or the service could not be edited until every
// server is back.
func countryProblems(r *store.ReadTx, pol *EdgePolicy, cur, next *apiv1.Service, edges []apiv1.NodeIdentity) ([]apiv1.ValidationProblem, error) {
	if pol.Reports == nil || !next.Access.Countries() {
		return nil, nil
	}
	var loading, lost []string
	var had map[string]apiv1.ShareMember
	if cur != nil && cur.Access.Countries() {
		var err error
		if had, err = selectedMembers(r, *cur, edges); err != nil {
			return nil, err
		}
	}
	for _, n := range edges {
		rep, known := pol.Reports(n.ID)
		if !known || !rep.Has(apiv1.FeatureCountryRules) || rep.GeoIPSHA256 != "" {
			continue
		}
		if _, m := had[n.ID]; had != nil && Delivers(*cur, n, m) {
			lost = append(lost, n.Name)
		} else {
			loading = append(loading, n.Name)
		}
	}
	field := next.EdgeFeatureField(apiv1.FeatureCountryRules)
	var out []apiv1.ValidationProblem
	if len(loading) > 0 {
		tail := ""
		if rec, err := countryRecord(r); err != nil {
			return nil, err
		} else if rec.SHA256 == "" {
			tail = " (the controller itself has not downloaded it yet; see the IP geolocation status and the setting geoip.enabled)"
		}
		out = append(out, problemf(apiv1.SeverityError, field, "country_database_loading",
			"%s still loading the country database: %s%s", serversAre(len(loading)), names(loading), tail))
	}
	if len(lost) > 0 {
		out = append(out, problemf(apiv1.SeverityWarning, field, "country_database_missing",
			"%s without the country database and do not serve this service until it is loaded: %s", serversAre(len(lost)), names(lost)))
	}
	return out, nil
}
