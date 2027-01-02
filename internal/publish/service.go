package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Options configure the controller-side Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write so cluster snapshots
	// are rebuilt at once (control.Service.Notify).
	Changed func()
	// Folder gives the nodes' live share folder states for resolutions
	// (nil: not checked).
	Folder FolderState
	// EdgeReports gives the edges' last feature reports (contract v47,
	// control.Service.EdgeReport). nil: not checked.
	EdgeReports EdgeReports
	// SiteDNS names what a draft of a site service would change in its
	// managed DNS (contract v51; dnsrecords.Service.PreviewSite), read in
	// the draft's transaction. nil: not previewed.
	SiteDNS func(r *store.ReadTx, cur *apiv1.Service, next apiv1.Service) ([]apiv1.ValidationProblem, error)
	// LookupReports gives the same for lookups (control.Service.LookupReport;
	// known false: not heard from). nil: not checked.
	LookupReports func(nodeID string) (rep apiv1.LookupReport, known bool)
	// Countries is the controller's country database, for the request check
	// (geoip.Controller). nil: country rules are reported as not checked.
	Countries CountryDB
	// BuiltFeatures replaces the features of this build (tests); nil:
	// BuiltFeatures().
	BuiltFeatures []apiv1.EdgeFeature
	// Rate gives a service's live request rate and egress (v25 console;
	// telemetry.Service.ServiceRate). nil or !ok: left out of responses.
	Rate func(serviceID string) (apiv1.ServiceRate, bool)
	// Tenancy enforces customer ownership (internal/tenancy). nil: only
	// unowned services can be written.
	Tenancy Tenancy
	// AllowOriginNetworks lists the non-public networks proxy endpoint
	// URLs may name by IP literal (controller.allow_origin_networks; card
	// 26). Host names are checked by each edge when it connects.
	AllowOriginNetworks []netip.Prefix
	// OriginNetworks, when set, replaces AllowOriginNetworks with the live
	// cluster setting origins.allow_networks (card ST1, read on every
	// write so console changes apply without a restart).
	OriginNetworks func() []netip.Prefix
	// OriginCredentials binds object-storage credential_ref names to the
	// customer IDs whose services may use them (controller.origin_credentials;
	// card 26b). Names absent or bound to no customer are operator
	// credentials, usable only by unowned services.
	OriginCredentials map[string][]string
	// CredentialRegistry returns the live registry (runtime setting
	// origins.credentials, card ST2); it replaces OriginCredentials.
	CredentialRegistry func() map[string][]string
	// Acks reports per-node apply acknowledgments for staged rollouts and
	// re-sends drifted snapshots (card 28; control.Service). nil: rollouts
	// never see nodes apply and stay at their first stage.
	Acks Acks
	// RolloutTick is how often Run evaluates rollouts and drift (default
	// 2s); DriftGrace how long a connected node may leave its snapshot
	// unapplied before it is re-sent (default 2m).
	RolloutTick time.Duration
	DriftGrace  time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// Tenancy checks customer ownership inside the service write transaction
// and reports customer suspension (internal/tenancy).
type Tenancy interface {
	CheckService(r *store.ReadTx, sv *apiv1.Service) error
	Suspension(r *store.ReadTx, customerID string) (apiv1.SuspensionReason, error)
}

// checkOwner returns the check of the origin restriction, certificate (card
// 27) and tenancy rules. Its refusals name another customer only to a
// caller of ctx who may read that customer.
func (s *Service) checkOwner(ctx context.Context) func(*store.ReadTx, *apiv1.Service) error {
	return func(r *store.ReadTx, sv *apiv1.Service) error { return auth.HideCustomerID(ctx, s.ownerError(r, sv)) }
}

func (s *Service) ownerError(r *store.ReadTx, sv *apiv1.Service) error {
	nets := s.opts.AllowOriginNetworks
	if s.opts.OriginNetworks != nil {
		nets = s.opts.OriginNetworks()
	}
	if err := checkOriginAddrs(sv, nets); err != nil {
		return err
	}
	// Card ST3: credential_ref may name a stored origin.s3 credential by
	// ID (it must exist), bound to customers like its name.
	reg, err := checkStoredCredentials(r, sv, s.registry())
	if err != nil {
		return err
	}
	if err := checkCredentials(sv, reg); err != nil {
		return err
	}
	if err := certs.CheckService(r, sv); err != nil {
		return err
	}
	if s.opts.Tenancy == nil {
		if sv.CustomerID != "" {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "customer ownership is not available").WithField("customer_id")
		}
		return nil
	}
	return s.opts.Tenancy.CheckService(r, sv)
}

// Service manages published services on the controller. It never serves
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger

	seqs        seqTracker
	driftMu     sync.Mutex
	redelivered map[string]time.Time // node ID -> last drift re-send

	// refused are the held credential refusals already audited (card
	// 26c; NoteRefusedCredentials), by service@revision/credential_ref.
	refusedMu sync.Mutex
	refused   map[string]bool

	// urlKeys holds the signing keys (RegisterURLKeys); nil: none.
	urlKeys *secrets.Service
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.RolloutTick <= 0 {
		opts.RolloutTick = 2 * time.Second
	}
	if opts.DriftGrace <= 0 {
		opts.DriftGrace = apiv1.DefaultDriftGraceSecs * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{src: src, opts: opts, log: opts.Logger, redelivered: map[string]time.Time{}}
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func decodeService(res store.Resource) (apiv1.Service, error) {
	var sv apiv1.Service
	if err := json.Unmarshal(res.Data, &sv); err != nil {
		return sv, apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
	}
	sv.Revision = res.Revision
	return sv, nil
}

func loadService(r *store.ReadTx, id string) (apiv1.Service, error) {
	res, err := r.Get(apiv1.ResourceService, id)
	if err != nil {
		return apiv1.Service{}, err
	}
	return decodeService(res)
}

// listAll pages through every live resource of kind; fn returning false
// stops.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) (bool, error)) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			more, err := fn(res)
			if err != nil || !more {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func validID(id, prefix, field string) error {
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return err.(*apiv1.Error).WithField(field)
	}
	return nil
}

// checkRefs verifies the origin share and every referenced site, group and
// node exists.
func checkRefs(r *store.ReadTx, sv *apiv1.Service) error {
	exists := func(kind apiv1.ResourceKind, id, field string) error {
		if _, err := r.Get(kind, id); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s does not exist", kind, id).WithField(field)
			}
			return err
		}
		return nil
	}
	if !sv.Origin.IsProxy() {
		if err := exists(apiv1.ResourceShare, sv.Origin.ShareID, "origin.share_id"); err != nil {
			return err
		}
	}
	// Cache to share (v43): the share the edges write to must exist.
	if sv.Origin.IsProxy() && sv.Cache.ShareOn() {
		if err := exists(apiv1.ResourceShare, sv.Cache.Share.ShareID, "cache.share.share_id"); err != nil {
			return err
		}
	}
	for _, l := range []struct {
		kind  apiv1.ResourceKind
		ids   []string
		field string
	}{
		{apiv1.ResourceSite, sv.Targets.SiteIDs, "targets.site_ids"},
		{apiv1.ResourceGroup, sv.Targets.GroupIDs, "targets.group_ids"},
		{apiv1.ResourceNode, sv.Targets.NodeIDs, "targets.node_ids"},
	} {
		for i, id := range l.ids {
			if err := exists(l.kind, id, fmt.Sprintf("%s[%d]", l.field, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// mayReadService reports, for the caller of ctx, whether it may read a
// service owned by a customer ("" = unowned): the scope rule of the
// service routes (auth.Scope.Has). A call without a principal is the
// controller itself and reads everything.
func mayReadService(ctx context.Context) func(customerID string) bool {
	if _, ok := auth.PrincipalFrom(ctx); !ok {
		return func(string) bool { return true }
	}
	return auth.ScopeFrom(ctx).Has
}

// checkConflicts returns the check that refuses a name used by another
// service and any binding (domain, path prefix, listener) another service
// already has. The refusal names the other service (message and detail
// service_id) only to a caller of ctx who may read it: a customer-scoped
// caller learns that the name or binding is taken, not by which service
// of another customer.
func checkConflicts(ctx context.Context) func(*store.ReadTx, *apiv1.Service) error {
	check := conflictCheck(mayReadService(ctx))
	return func(r *store.ReadTx, sv *apiv1.Service) error {
		if err := check(r, sv); err != nil {
			return err
		}
		// Site DNS provider and hosted adopt (contract v51, sitedomains.go).
		return checkSiteDNS(ctx, r, sv)
	}
}

// conflictCheck is checkConflicts for a caller described by may (customer
// ID of a service, "" = unowned -> whether the caller may read it).
func conflictCheck(may func(customerID string) bool) func(*store.ReadTx, *apiv1.Service) error {
	return func(r *store.ReadTx, sv *apiv1.Service) error {
		if err := listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
			o, err := decodeService(res)
			if err != nil || o.ID == sv.ID {
				return err == nil, err
			}
			see := may(o.CustomerID)
			if strings.EqualFold(o.Name, sv.Name) {
				if !see {
					return false, apiv1.Errorf(apiv1.CodeAlreadyExists, "service name %q is already used by another service", sv.Name).WithField("name")
				}
				return false, apiv1.Errorf(apiv1.CodeAlreadyExists, "service name %q is already used by %s", sv.Name, o.ID).
					WithField("name").WithDetail("service_id", o.ID)
			}
			if o.PathPrefix != sv.PathPrefix {
				return true, nil
			}
			for i, d := range sv.Domains {
				if !slices.Contains(o.Domains, d) {
					continue
				}
				for _, l := range sv.Listeners {
					if !slices.Contains(o.Listeners, l) {
						continue
					}
					field := fmt.Sprintf("domains[%d]", i)
					if !see {
						return false, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s://%s%s is already bound by another service", l, d, sv.PathPrefix).WithField(field)
					}
					return false, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s://%s%s is already bound by service %s", l, d, sv.PathPrefix, o.ID).
						WithField(field).WithDetail("service_id", o.ID)
				}
			}
			return true, nil
		}); err != nil {
			return err
		}
		// Site domains against zones and other sites (contract v51).
		return siteDomainConflicts(r, sv, may)
	}
}

func eventData(sv apiv1.Service) json.RawMessage { return mustJSON(eventFields(sv)) }

func eventFields(sv apiv1.Service) map[string]any {
	d := map[string]any{"name": sv.Name, "domains": sv.Domains, "path_prefix": sv.PathPrefix,
		"share_id": sv.Origin.ShareID, "customer_id": sv.CustomerID}
	if sv.Origin.IsProxy() {
		// Endpoint hosts only: URLs and credential references stay out of
		// the audit log.
		hosts := make([]string, 0, len(sv.Origin.Endpoints))
		for _, e := range sv.Origin.Endpoints {
			hosts = append(hosts, apiv1.EndpointHost(e.URL))
		}
		d["origin_kind"], d["origin_hosts"], d["cached"] = sv.Origin.Kind, hosts, sv.Cache != nil
	}
	return d
}

// CreateService publishes a new service.
func (s *Service) CreateService(ctx context.Context, actor apiv1.Actor, req apiv1.ServiceRequest) (apiv1.Service, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Service{}, err
	}
	sv := req.Service(apiv1.NewID(apiv1.PrefixService), 1)
	if err := sv.Validate(); err != nil {
		return apiv1.Service{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkRefs(&tx.ReadTx, &sv); err != nil {
			return err
		}
		if err := checkConflicts(ctx)(&tx.ReadTx, &sv); err != nil {
			return err
		}
		if err := s.checkOwner(ctx)(&tx.ReadTx, &sv); err != nil {
			return err
		}
		if err := s.checkEdge(&tx.ReadTx, &sv); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceService, sv.ID, mustJSON(sv), store.Change{Actor: actor, Summary: "service published",
			EventData: changeEvent(nil, sv)})
		return err
	})
	if err == nil {
		s.changed()
	}
	s.auditCredential(ctx, st, actor, &sv, err)
	return sv, err
}

// GetService returns service id.
func (s *Service) GetService(ctx context.Context, id string) (sv apiv1.Service, err error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return sv, err
	}
	st, err := s.store()
	if err != nil {
		return sv, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		sv, err = loadService(r, id)
		return err
	})
	return sv, err
}

// ListServices pages services by ID.
func (s *Service) ListServices(ctx context.Context, after string, limit int) ([]apiv1.Service, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.Service
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceService, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			sv, err := decodeService(x)
			if err != nil {
				return err
			}
			out = append(out, sv)
		}
		return nil
	})
	return out, err
}

// UpdateService replaces service id at revision expected. An identical
// request makes no new revision. Without AllowUnprotect a request that
// removes protection is refused.
func (s *Service) UpdateService(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.ServiceRequest, opts ...WriteOption) (apiv1.Service, error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return apiv1.Service{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Service{}, err
	}
	var sv apiv1.Service
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadService(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceService, id, expected, cur.Revision); err != nil {
			return err
		}
		sv = req.Service(id, cur.Revision)
		if bytes.Equal(mustJSON(sv), mustJSON(cur)) {
			sv = cur
			return nil
		}
		if err := checkNoActiveRollout(&tx.ReadTx, id); err != nil {
			return err
		}
		sv.Revision = expected + 1
		if err := sv.Validate(); err != nil {
			return err
		}
		if err := checkRefs(&tx.ReadTx, &sv); err != nil {
			return err
		}
		if err := checkConflicts(ctx)(&tx.ReadTx, &sv); err != nil {
			return err
		}
		if err := s.checkOwner(ctx)(&tx.ReadTx, &sv); err != nil {
			return err
		}
		removed, err := s.checkUnprotect(ctx, &tx.ReadTx, &cur, &sv, opts)
		if err != nil {
			return err
		}
		if err := s.checkEdge(&tx.ReadTx, &sv); err != nil {
			return err
		}
		changed = true
		if _, err = tx.Update(apiv1.ResourceService, id, expected, mustJSON(sv), store.Change{Actor: actor, Summary: "service updated",
			EventData: changeEvent(&cur, sv)}); err != nil {
			return err
		}
		return appendUnprotected(tx, actor, &sv, removed, "update")
	})
	if err == nil && changed {
		s.changed()
	}
	s.auditCredential(ctx, st, actor, &sv, err)
	return sv, err
}

// DeleteService unpublishes service id; edges stop serving it as soon as
// their snapshot updates, and at the latest after its policy TTL. Without
// AllowUnprotect a protected service is not deleted while another one
// would answer its path.
func (s *Service) DeleteService(ctx context.Context, actor apiv1.Actor, id string, expected uint64, opts ...WriteOption) error {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadService(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceService, id, expected, cur.Revision); err != nil {
			return err
		}
		removed, err := s.checkUnprotect(ctx, &tx.ReadTx, &cur, nil, opts)
		if err != nil {
			return err
		}
		if err := appendUnprotected(tx, actor, &cur, removed, "delete"); err != nil {
			return err
		}
		if _, err = tx.Delete(apiv1.ResourceService, id, expected, store.Change{Actor: actor, Summary: "service unpublished",
			EventData: eventData(cur)}); err != nil {
			return err
		}
		if err := deleteServiceCache(tx, actor, id); err != nil {
			return err
		}
		// Unpublishing always works, even mid-rollout: the rollout goes too.
		ro, ok, err := loadRollout(&tx.ReadTx, id)
		if err != nil || !ok {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceServiceRollout, id, ro.Revision, store.Change{Actor: actor, Summary: "rollout removed with its service"})
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

// ResolveService explains where service id is placed and which selected
// nodes serve it now.
func (s *Service) ResolveService(ctx context.Context, id string) (apiv1.ServiceResolution, error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return apiv1.ServiceResolution{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceResolution{}, err
	}
	var (
		sv        apiv1.Service
		nodes     []apiv1.NodeIdentity
		members   = map[string]apiv1.ShareMember{}
		suspended apiv1.SuspensionReason
		pol       *EdgePolicy
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		if sv, err = loadService(r, id); err != nil {
			return err
		}
		if pol, _, err = s.edgePolicy(r, nil); err != nil {
			return err
		}
		if s.opts.Tenancy != nil {
			if suspended, err = s.opts.Tenancy.Suspension(r, sv.CustomerID); err != nil {
				return err
			}
		}
		if err := listAll(r, apiv1.ResourceNode, func(res store.Resource) (bool, error) {
			var n apiv1.NodeIdentity
			if err := json.Unmarshal(res.Data, &n); err != nil {
				return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
			}
			n.Revision = res.Revision
			nodes = append(nodes, n)
			return true, nil
		}); err != nil {
			return err
		}
		for _, n := range nodes {
			if sel, _ := Selects(sv.Targets, n); !sel {
				continue
			}
			res, err := r.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, sv.Origin.ShareID))
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				continue
			}
			if err != nil {
				return err
			}
			var m apiv1.ShareMember
			if err := json.Unmarshal(res.Data, &m); err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
			}
			members[n.ID] = m
		}
		return nil
	})
	if err != nil {
		return apiv1.ServiceResolution{}, err
	}
	res := pol.Resolve(sv, Live(nodes), members, s.opts.Folder)
	res.Suspended = suspended
	return res, nil
}
