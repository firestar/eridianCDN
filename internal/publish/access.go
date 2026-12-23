package publish

import (
	"net/http"
	"net/netip"

	apiv1 "eridian/api/v1"
)

// Access rules (package E, contract sections 10.1 to 10.3). Not built: edges
// do not report the features and refuse services that need them, so no step
// below runs for one.

const (
	accessRulesBuilt  = false
	countryRulesBuilt = false
)

// accessSet are the access rules as compiled for one service.
type accessSet struct{}

func compileAccess(sv *apiv1.NodeService) (*accessSet, error) {
	if sv.Access == nil {
		return nil, nil
	}
	if err := sv.Access.Validate(); err != nil {
		return nil, err
	}
	return &accessSet{}, nil
}

// CountryDB is the loaded country database (geoip.Node).
type CountryDB interface {
	// Country is addr's country code; ok false when it has none.
	Country(addr netip.Addr) (code string, ok bool)
	// SHA256 is the loaded database, "" without one.
	SHA256() string
}

// accessReady says why a service with access rules cannot be served now
// ("" = it can), such as a missing country database. It is part of the gate,
// so lookups choose another edge.
func (e *Edge) accessReady(rt *route) string {
	if rt.svc.Access.Countries() && (e.Countries == nil || e.Countries.SHA256() == "") {
		return "this edge has not loaded the country database yet"
	}
	return ""
}

// checkAccess is step 9.
func (e *Edge) checkAccess(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if st.rt.svc.Access == nil {
		return false
	}
	// Not reached while the feature is not built; never serve unchecked.
	e.refuse(w, st, "address_denied", "this address may not use this service")
	return true
}

func previewAccess(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
