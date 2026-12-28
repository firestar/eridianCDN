package dnshost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/httpapi"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// ConfirmNameserver is the query parameter that confirms taking an
// assigned nameserver out of service or renaming nameservers
// (?confirm_nameserver=true).
const ConfirmNameserver = "confirm_nameserver"

// maxGuardBody bounds the bodies the guard reads (they are passed on).
const maxGuardBody = 1 << 20

// Guard wraps the controller's API handler. Requests that take a server
// that is an assigned nameserver of a hosted domain out of service are
// refused (failed_precondition, details reason nameserver_assigned and the
// domains) unless they carry ?confirm_nameserver=true:
//
//	POST /api/v1/nodes/{id}/decommission, POST /api/v1/nodes/{id}/revoke
//	POST /api/v1/nodes/{id}/delivery          delivery draining
//	POST /api/v1/fleet/actions                decommission, revoke, drain
//	PUT  /api/v1/nodes/{id}/agent-settings    nameserver.enabled resolving to off
//	PUT  /api/v1/groups/{id}/agent-settings   (for any assigned server)
//	PUT  /api/v1/settings/node
//	POST /api/v1/nodes/{id}/agent-settings/rollback   the restored version, likewise
//	POST /api/v1/groups/{id}/agent-settings/rollback
//	POST /api/v1/settings/node/rollback
//
// Changing the cluster setting dns.nameserver_domain so that a server gets
// another nameserver name or loses its name is refused the same way with
// reason nameserver_renamed (checkNameChange, contract v50):
//
//	PUT  /api/v1/settings/cluster
//	POST /api/v1/settings/cluster/rollback
//
// So is a name typed on a server (PUT and rollback of its agent-settings)
// that another server has automatically, because that one gets a new name
// (checkTypedName).
//
// The guard authenticates like the route it protects (cluster.edit) before
// it looks, so it tells nothing to a caller who could not make the change.
func (s *Service) Guard(a *auth.Service, next http.Handler) http.Handler {
	m := http.NewServeMux()
	guard := func(pattern string, check func(r *http.Request, body []byte) error) {
		// Protect resolves the session or credential (the API mux behind
		// next does it again); Require checks the route's permission.
		m.Handle(pattern, a.Protect(a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxGuardBody+1))
			if err != nil || len(body) > maxGuardBody {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable"))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if err := check(r, body); err != nil {
				httpapi.WriteError(w, err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		}))))
	}
	node := func(what string) func(r *http.Request, _ []byte) error {
		return func(r *http.Request, _ []byte) error {
			return s.CheckRemoval(r.Context(), r.PathValue("id"), what, false)
		}
	}
	guard("POST /api/v1/nodes/{id}/decommission", node("decommissioning"))
	guard("POST /api/v1/nodes/{id}/revoke", node("revoking"))
	guard("POST /api/v1/nodes/{id}/delivery", func(r *http.Request, body []byte) error {
		var d apiv1.NodeDelivery
		if json.Unmarshal(body, &d) != nil || d.Delivery != apiv1.DeliveryDraining {
			return nil
		}
		return s.CheckRemoval(r.Context(), r.PathValue("id"), "draining", false)
	})
	guard("POST /api/v1/fleet/actions", func(r *http.Request, body []byte) error {
		var fa apiv1.FleetAction
		if json.Unmarshal(body, &fa) != nil {
			return nil
		}
		what := map[apiv1.FleetActionKind]string{apiv1.FleetDecommission: "decommissioning", apiv1.FleetRevoke: "revoking", apiv1.FleetDrain: "draining"}[fa.Action]
		if what == "" {
			return nil
		}
		for _, n := range fa.Nodes {
			if err := s.CheckRemoval(r.Context(), n.ID, what, false); err != nil {
				return err
			}
		}
		return nil
	})
	settings := func(scope func(r *http.Request) string) func(r *http.Request, body []byte) error {
		return func(r *http.Request, body []byte) error {
			var rec apiv1.AgentSettings
			if json.Unmarshal(body, &rec) != nil {
				return nil // the route refuses it
			}
			return s.checkSettings(r.Context(), scope(r), rec)
		}
	}
	guard("PUT /api/v1/nodes/{id}/agent-settings", settings(func(r *http.Request) string { return r.PathValue("id") }))
	guard("PUT /api/v1/groups/{id}/agent-settings", settings(func(r *http.Request) string { return r.PathValue("id") }))
	guard("PUT /api/v1/settings/node", settings(func(*http.Request) string { return apiv1.NodeDefaultsID }))
	// A rollback stores an earlier version again: checked like a PUT of it.
	rollback := func(scope func(r *http.Request) string) func(r *http.Request, body []byte) error {
		return func(r *http.Request, body []byte) error {
			var rb apiv1.VersionRollback
			if json.Unmarshal(body, &rb) != nil {
				return nil // the route refuses it
			}
			rec, ok, err := s.restoredVersion(r.Context(), scope(r), rb.Revision)
			if err != nil || !ok {
				return err
			}
			return s.checkSettings(r.Context(), scope(r), rec)
		}
	}
	// Contract v50: the nameserver domain renames the automatic names.
	guard("PUT /api/v1/settings/cluster", func(r *http.Request, body []byte) error {
		var d apiv1.SettingsDocument
		if json.Unmarshal(body, &d) != nil {
			return nil // the route refuses it
		}
		return s.checkNameChange(r.Context(), func(*store.ReadTx) (string, bool, error) { return nsauto.ValueDomainID(d.Values), true, nil })
	})
	guard("POST /api/v1/settings/cluster/rollback", func(r *http.Request, body []byte) error {
		var rb apiv1.SettingsRollback
		if json.Unmarshal(body, &rb) != nil {
			return nil
		}
		return s.checkNameChange(r.Context(), func(r *store.ReadTx) (string, bool, error) { return nsauto.SettingDomainIDAt(r, rb.Revision) })
	})
	guard("POST /api/v1/nodes/{id}/agent-settings/rollback", rollback(func(r *http.Request) string { return r.PathValue("id") }))
	guard("POST /api/v1/groups/{id}/agent-settings/rollback", rollback(func(r *http.Request) string { return r.PathValue("id") }))
	guard("POST /api/v1/settings/node/rollback", rollback(func(*http.Request) string { return apiv1.NodeDefaultsID }))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get(ConfirmNameserver) == "true" {
			next.ServeHTTP(w, r)
			return
		}
		if _, pattern := m.Handler(r); pattern != "" {
			m.ServeHTTP(w, r) // sets the path values
			return
		}
		next.ServeHTTP(w, r)
	})
}

// restoredVersion is the record a rollback of id to revision stores:
// revision 0 is no settings (inherit everything), else the version in
// id's history. ok is false when it cannot be told (no history reader, or
// the revision is not in the history: the route refuses that).
func (s *Service) restoredVersion(ctx context.Context, id string, revision uint64) (apiv1.AgentSettings, bool, error) {
	if revision == 0 {
		return apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings}, true, nil
	}
	if s.opts.AgentSettingsHistory == nil {
		return apiv1.AgentSettings{}, false, nil
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AgentSettings{}, false, err
	}
	var hist []apiv1.AgentSettings
	if err := st.View(ctx, func(r *store.ReadTx) error {
		hist, err = s.opts.AgentSettingsHistory(r, id)
		return err
	}); err != nil {
		return apiv1.AgentSettings{}, false, err
	}
	for _, h := range hist {
		if h.Revision == revision {
			return h, true, nil
		}
	}
	return apiv1.AgentSettings{}, false, nil
}

// checkSettings is every check of a settings record about to be stored for
// scope (a server, a group or the cluster default).
func (s *Service) checkSettings(ctx context.Context, scope string, rec apiv1.AgentSettings) error {
	if err := s.checkSwitchOff(ctx, scope, rec); err != nil || apiv1.ValidateID(scope, apiv1.PrefixNode) != nil {
		return err // a name counts on a server's own settings only
	}
	return s.checkTypedName(ctx, scope, rec)
}

// checkSwitchOff refuses a settings record (of a server, a group or the
// cluster default, scope its ID) that would turn nameserver.enabled off on
// a server assigned to a hosted domain.
func (s *Service) checkSwitchOff(ctx context.Context, scope string, rec apiv1.AgentSettings) error {
	if s.opts.AgentSettings == nil {
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var off []string
	var doms []string
	err = st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		assigned := map[string][]string{}
		for _, d := range ds {
			if d.Backend == apiv1.DNSBackendEridian {
				for _, id := range d.NameserverNodeIDs {
					assigned[id] = append(assigned[id], d.Name)
				}
			}
		}
		if len(assigned) == 0 {
			return nil
		}
		recs, err := s.opts.AgentSettings(r)
		if err != nil {
			return err
		}
		after := map[string]apiv1.AgentSettings{}
		for k, v := range recs {
			after[k] = v
		}
		after[scope] = rec
		groups := map[string]string{}
		if err := listAll(r, apiv1.ResourceGroup, func(res store.Resource) error {
			var g struct{ Name string }
			_ = json.Unmarshal(res.Data, &g)
			groups[res.ID] = g.Name
			return nil
		}); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			names, ok := assigned[res.ID]
			if !ok {
				return nil
			}
			var n apiv1.NodeIdentity
			if json.Unmarshal(res.Data, &n) != nil {
				return nil
			}
			// Only the switch counts here, so automatic names do not matter.
			was := control.NameserverSettings(resolve(recs, groups, n), n.ID, nsauto.Names{}).Enabled
			now := control.NameserverSettings(resolve(after, groups, n), n.ID, nsauto.Names{}).Enabled
			if was && !now {
				off = append(off, n.Name)
				for _, d := range names {
					if !slices.Contains(doms, d) {
						doms = append(doms, d)
					}
				}
			}
			return nil
		})
	})
	if err != nil || len(off) == 0 {
		return err
	}
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "this turns the nameserver off on %s, assigned to %s: they stop answering; take them out of the domains' nameservers first, or confirm",
		strings.Join(off, ", "), strings.Join(doms, ", ")).WithDetail("reason", "nameserver_assigned").WithDetail("domains", strings.Join(doms, ",")).
		WithField(ConfirmNameserver)
}
