package publish

import (
	"net/http"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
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
	if !needs {
		return nil
	}
	have := map[apiv1.OriginEndpoint]bool{}
	add := func(o apiv1.ServiceOrigin) {
		for _, e := range o.Endpoints {
			if e.CredentialRef != "" {
				have[credentialKey(e)] = true
			}
		}
	}
	if serviceID != "" {
		sv, err := s.GetService(r.Context(), serviceID)
		switch {
		case err == nil:
			add(sv.Origin)
		case apiv1.CodeOf(err) != apiv1.CodeNotFound:
			return err
		}
	}
	if draft != nil {
		add(draft.Service("", 0).Origin)
	}
	for _, e := range want {
		if e.CredentialRef != "" && !s.credentialBound(e.CredentialRef, next.CustomerID) && !have[credentialKey(e)] {
			return a.RequireInfrastructure(r, auth.PermServiceEdit, "setting or changing an origin credential_ref")
		}
	}
	return nil
}
