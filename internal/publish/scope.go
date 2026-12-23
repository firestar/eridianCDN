package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
)

// credentialKey is what a credential-bearing origin endpoint reaches: the
// endpoint without its display name and timeout.
func credentialKey(e apiv1.OriginEndpoint) apiv1.OriginEndpoint {
	e.Name, e.TimeoutSeconds = "", 0
	return e
}

// scopedCredentials refuses origin endpoints with a credential_ref that a
// customer-scoped caller did not inherit and that is not registered for
// the service's customer (controller.origin_credentials, card 26b).
// Origin credentials are access keys operators configure on every edge
// (edge.origin_credentials); unregistered ones belong to no customer, so a
// scoped member choosing one, or pointing an inherited one at another
// bucket, could publish another customer's private objects under its own
// domain. Inherited endpoints are those of service serviceID (if it
// exists) and of draft (if set), unchanged. Infrastructure scope may set
// any credential (checkCredentials still binds it to the owner).
//
// Signing keys (signed_urls.key_ids, contract v47) belong to no customer
// either: a scoped caller may reorder and remove those the service or draft
// has, but not add one.
func (s *Service) scopedCredentials(a *auth.Service, r *http.Request, req *apiv1.ServiceRequest, serviceID string, draft *apiv1.ServiceRequest) error {
	if req == nil || auth.ScopeFrom(r.Context()).All() {
		return nil
	}
	next := req.Service("", 0)
	want := next.Origin.Endpoints
	needs := false
	for _, e := range want {
		needs = needs || (e.CredentialRef != "" && !s.credentialBound(e.CredentialRef, next.CustomerID))
	}
	var keys []string // signing keys to be checked, likewise
	if next.SignedURLs != nil {
		keys = next.SignedURLs.KeyIDs
	}
	if !needs && len(keys) == 0 {
		return nil
	}
	have, haveKeys := map[apiv1.OriginEndpoint]bool{}, map[string]bool{}
	add := func(sv apiv1.Service) {
		for _, e := range sv.Origin.Endpoints {
			if e.CredentialRef != "" {
				have[credentialKey(e)] = true
			}
		}
		if sv.SignedURLs != nil {
			for _, id := range sv.SignedURLs.KeyIDs {
				haveKeys[id] = true
			}
		}
	}
	if serviceID != "" {
		sv, err := s.GetService(r.Context(), serviceID)
		switch {
		case err == nil:
			add(sv)
		case apiv1.CodeOf(err) != apiv1.CodeNotFound:
			return err
		}
	}
	if draft != nil {
		add(draft.Service("", 0))
	}
	for _, e := range want {
		if e.CredentialRef != "" && !s.credentialBound(e.CredentialRef, next.CustomerID) && !have[credentialKey(e)] {
			return a.RequireInfrastructure(r, auth.PermServiceEdit, "setting or changing an origin credential_ref")
		}
	}
	for _, id := range keys {
		if !haveKeys[id] {
			return a.RequireInfrastructure(r, auth.PermServiceEdit, "adding a signing key to a service")
		}
	}
	return nil
}
