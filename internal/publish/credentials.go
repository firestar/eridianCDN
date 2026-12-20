package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// reasonCredentialNotBound marks a refused origin credential_ref (card 26b).
const reasonCredentialNotBound = "credential_not_bound"

// checkCredentials binds object-storage credential_ref names to owners
// (card 26b; controller.origin_credentials). An owned service may use only
// credentials registered for its customer; an unowned service only
// credentials bound to no customer (operator credentials: registered with
// no customers, or not registered at all). Edges sign requests with any
// configured key, so this is what keeps one customer's key off another
// customer's domain.
func checkCredentials(sv *apiv1.Service, reg map[string][]string) error {
	for i, e := range sv.Origin.Endpoints {
		if e.CredentialRef == "" {
			continue
		}
		owners := reg[e.CredentialRef]
		var msg string
		switch {
		case sv.CustomerID == "" && len(owners) > 0:
			msg = fmt.Sprintf("credential_ref %q is bound to customers; an unowned service may use only operator credentials", e.CredentialRef)
		case sv.CustomerID != "" && !slices.Contains(owners, sv.CustomerID):
			msg = fmt.Sprintf("credential_ref %q is not registered for customer %s (controller.origin_credentials)", e.CredentialRef, sv.CustomerID)
		default:
			continue
		}
		return apiv1.NewError(apiv1.CodeFailedPrecondition, msg).
			WithField(fmt.Sprintf("origin.endpoints[%d].credential_ref", i)).
			WithDetail("reason", reasonCredentialNotBound).WithDetail("credential_ref", e.CredentialRef)
	}
	return nil
}

// checkStoredCredentials checks credential_refs naming stored credentials
// by ID (card ST3): each must exist and be of kind origin.s3. It returns
// reg with those IDs bound to the customers of the credential's name.
func checkStoredCredentials(r *store.ReadTx, sv *apiv1.Service, reg map[string][]string) (map[string][]string, error) {
	out := reg
	for i, e := range sv.Origin.Endpoints {
		if !apiv1.IsStoredCredentialRef(e.CredentialRef) {
			continue
		}
		field := fmt.Sprintf("origin.endpoints[%d].credential_ref", i)
		res, err := r.Get(apiv1.ResourceStoredCredential, e.CredentialRef)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s does not exist", e.CredentialRef).WithField(field)
		}
		if err != nil {
			return nil, err
		}
		var sc apiv1.StoredCredential
		if json.Unmarshal(res.Data, &sc) != nil || sc.Kind != apiv1.CredentialKindOriginS3 {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s is not an origin credential (kind %s)",
				e.CredentialRef, apiv1.CredentialKindOriginS3).WithField(field)
		}
		if owners, ok := reg[sc.Name]; ok {
			if len(out) == len(reg) {
				out = make(map[string][]string, len(reg)+1)
				for k, v := range reg {
					out[k] = v
				}
			}
			out[e.CredentialRef] = owners
		}
	}
	return out, nil
}

// auditCredential records a refused credential_ref as
// service.credential_refused (no-op for other errors).
func (s *Service) auditCredential(ctx context.Context, st *store.Store, actor apiv1.Actor, sv *apiv1.Service, err error) {
	var ae *apiv1.Error
	if !errors.As(err, &ae) || ae.Details["reason"] != reasonCredentialNotBound {
		return
	}
	ev := apiv1.Event{Type: "service.credential_refused", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: sv.ID},
		Data:    mustJSON(map[string]any{"customer_id": sv.CustomerID, "credential_ref": ae.Details["credential_ref"], "field": ae.Field})}
	if _, aerr := st.Append(context.WithoutCancel(ctx), ev); aerr != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", aerr)
	}
}

// credentialBound reports whether credential name is registered for
// customerID (non-empty).
func (s *Service) credentialBound(name, customerID string) bool {
	return customerID != "" && slices.Contains(s.registry()[name], customerID)
}

// registry is the live origin credential registry (card ST2).
func (s *Service) registry() map[string][]string {
	if s.opts.CredentialRegistry != nil {
		return s.opts.CredentialRegistry()
	}
	return s.opts.OriginCredentials
}

// CredentialNames lists the registered origin credential names usable by
// customerID ("": operator names) for the service form (card ST2).
func (s *Service) CredentialNames(customerID string) []string {
	var out []string
	for name, custs := range s.registry() {
		if (customerID == "" && len(custs) == 0) || (customerID != "" && slices.Contains(custs, customerID)) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// CredentialRefusal is a stored service spec held from delivery because
// its credential_ref fails checkCredentials against the current registry
// (card 26c): stored before card 26b, or the registry changed since.
type CredentialRefusal struct {
	Service apiv1.Service
	Err     *apiv1.Error
}

// HoldRefusedCredentials re-checks every stored service, and every active
// rollout's previous spec, against reg when snapshots are built (card
// 26c). A refused current spec is removed from the returned services; a
// refused previous spec is dropped from ro, so nodes not yet released get
// no spec for that service. Edges sign with any key they hold, so a
// refused spec must never reach them. ro is modified in place.
func HoldRefusedCredentials(services []apiv1.Service, ro Rollouts, reg map[string][]string) ([]apiv1.Service, []CredentialRefusal) {
	var refused []CredentialRefusal
	refusal := func(sv *apiv1.Service) bool {
		var ae *apiv1.Error
		if err := checkCredentials(sv, reg); errors.As(err, &ae) {
			refused = append(refused, CredentialRefusal{Service: *sv, Err: ae})
			return true
		}
		return false
	}
	kept := services[:0:0]
	for i := range services {
		if !refusal(&services[i]) {
			kept = append(kept, services[i])
		}
	}
	for _, a := range ro {
		if a.previous != nil && refusal(a.previous) {
			a.previous = nil
		}
	}
	return kept, refused
}

// NoteRefusedCredentials records each refusal as one
// service.credential_refused event (card 26c), once per service revision
// and credential_ref for this controller process. Called by the control
// stream after every snapshot rebuild; it must not block long.
func (s *Service) NoteRefusedCredentials(ctx context.Context, refused []CredentialRefusal) {
	if len(refused) == 0 {
		return
	}
	st, err := s.store()
	if err != nil {
		return
	}
	for _, r := range refused {
		key := fmt.Sprintf("%s@%d/%s", r.Service.ID, r.Service.Revision, r.Err.Details["credential_ref"])
		s.refusedMu.Lock()
		seen := s.refused[key]
		if s.refused == nil {
			s.refused = map[string]bool{}
		}
		s.refused[key] = true
		s.refusedMu.Unlock()
		if seen {
			continue
		}
		s.log.Warn("service held from delivery: credential_ref not bound", "service", r.Service.ID,
			"revision", r.Service.Revision, "customer", r.Service.CustomerID, "credential_ref", r.Err.Details["credential_ref"])
		ev := apiv1.Event{Type: "service.credential_refused", Source: apiv1.Source{Role: apiv1.RoleController},
			Actor:   apiv1.Actor{Kind: apiv1.ActorSystem, ID: "publish"},
			Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: r.Service.ID},
			Data: mustJSON(map[string]any{"customer_id": r.Service.CustomerID, "credential_ref": r.Err.Details["credential_ref"],
				"field": r.Err.Field, "revision": r.Service.Revision, "delivery": "held"})}
		if _, aerr := st.Append(context.WithoutCancel(ctx), ev); aerr != nil {
			s.log.Error("audit write failed", "type", ev.Type, "err", aerr)
			s.refusedMu.Lock()
			delete(s.refused, key) // retry on the next rebuild
			s.refusedMu.Unlock()
		}
	}
}
