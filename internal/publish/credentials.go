package publish

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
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

// auditCredential records a refused credential_ref as
// service.credential_refused (no-op for other errors).
func (s *Service) auditCredential(ctx context.Context, st *store.Store, actor apiv1.Actor, sv *apiv1.Service, err error) {
	var ae *apiv1.Error
	if !errors.As(err, &ae) || ae.Details["reason"] != reasonCredentialNotBound {
		return
	}
	ev := apiv1.Event{Type: "service.credential_refused", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: sv.ID},
		Data: mustJSON(map[string]any{"customer_id": sv.CustomerID, "credential_ref": ae.Details["credential_ref"], "field": ae.Field})}
	if _, aerr := st.Append(context.WithoutCancel(ctx), ev); aerr != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", aerr)
	}
}

// credentialBound reports whether credential name is registered for
// customerID (non-empty).
func (s *Service) credentialBound(name, customerID string) bool {
	return customerID != "" && slices.Contains(s.opts.OriginCredentials[name], customerID)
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
