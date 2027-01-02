package mcpdelivery

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// ---- inputs and outputs ----

// ServiceIn names a service.
type ServiceIn struct {
	ServiceID string `json:"service_id" jsonschema:"service ID (svc_...)"`
	// Drift adds per-node drift (expected vs applied revision).
	Drift bool `json:"drift,omitempty" jsonschema:"also report per-node drift between the expected and applied revision"`
	// Purges adds the edge cache state and purge history (card W4).
	Purges bool `json:"purges,omitempty" jsonschema:"proxy services: also report the cache policy, purge sequence and retained purge history"`
}

// ServiceDetail is a service with where and how it is delivered.
type ServiceDetail struct {
	Service apiv1.Service           `json:"service"`
	Targets apiv1.ServiceResolution `json:"targets"`
	Rollout *apiv1.ServiceRollout   `json:"rollout,omitempty"`
	Drift   *apiv1.ServiceDrift     `json:"drift,omitempty"`
	Cache   *apiv1.ServiceCache     `json:"cache,omitempty" jsonschema:"with purges: the cache policy, purge sequence and purge history"`
	Zones   []apiv1.ZoneRoute       `json:"zones,omitempty" jsonschema:"zone routes of the service (needs cluster.read)"`
	Notes   []string                `json:"notes,omitempty"`
}

// DriftReconcileIn redelivers a service to its drifted nodes.
type DriftReconcileIn struct {
	ServiceID string `json:"service_id" jsonschema:"service ID (svc_...)"`
	Confirm   string `json:"confirm,omitempty"`
}

// DraftsIn lists drafts.
type DraftsIn struct {
	ServiceID string `json:"service_id,omitempty" jsonschema:"only drafts of this service"`
	Cursor    string `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// DraftIn names a draft.
type DraftIn struct {
	DraftID string `json:"draft_id" jsonschema:"draft ID (sdr_...)"`
}

// DraftDeleteIn deletes a draft.
type DraftDeleteIn struct {
	DraftID          string `json:"draft_id" jsonschema:"draft ID (sdr_...)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the draft is still at this revision"`
}

// DraftView is a draft with its validation and placement preview.
type DraftView struct {
	Draft   apiv1.ServiceDraft   `json:"draft"`
	Preview apiv1.ServicePreview `json:"preview"`
	// BecomesPublic says what publishing the draft opens.
	BecomesPublic []string `json:"becomes_public,omitempty" jsonschema:"what publishing opens because the draft removes protection; needs the user's agreement and allow_unprotect"`
	Notes         []string `json:"notes,omitempty"`
	Next          string   `json:"next"`
}

// Clearable draft fields.
var draftClearable = append(append([]string{"description", "origin_path", "index_document", "customer_id", "health_check", "cache", "cache.share", "tls"},
	edgeClearable...), deliveryClearable...)

// DraftSaveIn creates or edits a draft. Unset fields keep the base spec:
// the draft's (draft_id), the service's (service_id) or empty (new
// service). Lists replace the base list when given ([] clears it).
type DraftSaveIn struct {
	DraftID          string   `json:"draft_id,omitempty" jsonschema:"edit this draft (sdr_...); omit to create one"`
	ServiceID        string   `json:"service_id,omitempty" jsonschema:"create a draft changing this service (svc_...); omit both IDs for a new service"`
	ExpectedRevision uint64   `json:"expected_revision,omitempty" jsonschema:"when editing: fail unless the draft is still at this revision"`
	Rebase           bool     `json:"rebase,omitempty" jsonschema:"when editing: rebase the draft onto the service's current revision (after the service changed)"`
	Name             string   `json:"name,omitempty"`
	Description      string   `json:"description,omitempty"`
	Domains          []string `json:"domains,omitempty" jsonschema:"host names served (lowercase, no port, no wildcard)"`
	PathPrefix       string   `json:"path_prefix,omitempty" jsonschema:"\"/\" or \"/a/b/\""`
	Listeners        []string `json:"listeners,omitempty"`
	// OriginKind switches the origin explicitly (card W4).
	OriginKind  string           `json:"origin_kind,omitempty" jsonschema:"share or proxy; needed to switch a service between a share and proxy endpoints (default: the base's kind; share for a new service)"`
	ShareID     string           `json:"share_id,omitempty" jsonschema:"share origin: serve this share (share_...)"`
	OriginPath  string           `json:"origin_path,omitempty" jsonschema:"share origin: subfolder to serve (no leading slash)"`
	Endpoints   []EndpointIn     `json:"endpoints,omitempty" jsonschema:"proxy origin: upstream servers or object-storage buckets in preference order (replaces the list); auth_ref names a stored origin credential, never a secret"`
	HealthCheck *HealthCheckEdit `json:"health_check,omitempty" jsonschema:"proxy origin: active endpoint probes; only the fields given change"`
	Cache       *CacheEdit       `json:"cache,omitempty" jsonschema:"proxy origin: edge cache policy; only the fields given change (a new policy starts from the defaults)"`
	// Delivery mode (contract v51), see site.go.
	Delivery *DeliveryEdit `json:"delivery,omitempty" jsonschema:"delivery mode: files (download CDN, default) or site (a whole web application: every method, cookies and logins pass to a proxy origin); only the fields given change. Guide topic site-mode"`
	TLS      *TLSEdit      `json:"tls,omitempty" jsonschema:"HTTPS options; only the fields given change"`
	// Edge features (contract v47), see edge_features.go.
	Compression      *CompressionEdit `json:"compression,omitempty" jsonschema:"send text-like files compressed; the first request of a file and ranges stay plain"`
	Headers          *HeadersEdit     `json:"headers,omitempty" jsonschema:"response headers; only the fields given change"`
	CORS             *CORSEdit        `json:"cors,omitempty" jsonschema:"which sites' scripts may read answers; not access control"`
	SignedURLs       *SignedURLsEdit  `json:"signed_urls,omitempty" jsonschema:"protection: serve only requests with a valid signature, for the whole service"`
	Access           *AccessEdit      `json:"access,omitempty" jsonschema:"protection: IP and country rules; not behind a load balancer that hides client addresses. Country rules: save the draft, wait until the servers have the database, then publish"`
	RateLimit        *RateLimitEdit   `json:"rate_limit,omitempty" jsonschema:"limits load per client, on each server separately; not DDoS protection, and not behind a load balancer that hides client addresses"`
	Rules            []PathRuleIn     `json:"rules,omitempty" jsonschema:"path rules in order, the first match wins (replaces the list: send every rule); not a protection"`
	AccessLog        *AccessLogEdit   `json:"access_log,omitempty" jsonschema:"one line per request, kept on each server; holds personal data"`
	SiteIDs          []string         `json:"site_ids,omitempty" jsonschema:"target sites (site_...)"`
	GroupIDs         []string         `json:"group_ids,omitempty" jsonschema:"target groups (grp_...)"`
	NodeIDs          []string         `json:"node_ids,omitempty" jsonschema:"target nodes (node_...)"`
	ExcludeNodeIDs   []string         `json:"exclude_node_ids,omitempty" jsonschema:"nodes excluded from the targets"`
	IndexDocument    string           `json:"index_document,omitempty" jsonschema:"file served for directory requests, e.g. index.html"`
	PolicyTTLSeconds int              `json:"policy_ttl_seconds,omitempty" jsonschema:"how long edges keep serving without controller contact"`
	CustomerID       string           `json:"customer_id,omitempty" jsonschema:"owning customer (cust_...)"`
	Clear            []string         `json:"clear,omitempty" jsonschema:"fields to reset to empty (health_check, cache, tls and the edge settings remove the whole setting; a dotted name removes that part only)"`
}

// PublishIn rolls a draft out.
type PublishIn struct {
	DraftID             string               `json:"draft_id" jsonschema:"draft to activate (sdr_...)"`
	Stages              []apiv1.RolloutStage `json:"stages,omitempty" jsonschema:"cumulative stages ending at 100 percent; default one stage of 100"`
	Manual              bool                 `json:"manual,omitempty" jsonschema:"stages advance only through eridian_delivery_rollout_action advance"`
	BakeSeconds         int                  `json:"bake_seconds,omitempty" jsonschema:"wait after a complete stage before the next"`
	StageTimeoutSeconds int                  `json:"stage_timeout_seconds,omitempty"`
	MaxFailedNodes      int                  `json:"max_failed_nodes,omitempty" jsonschema:"failures tolerated before the rollout pauses"`
	Disconnected        string               `json:"disconnected,omitempty" jsonschema:"skip (default) or wait for released nodes that are offline"`
	AllowUnprotect      bool                 `json:"allow_unprotect,omitempty"`
	Confirm             string               `json:"confirm,omitempty"`
}

// RolloutPreviewIn asks which nodes each stage of a rollout of a draft
// would release (card PG5); the strategy fields are publish's.
type RolloutPreviewIn struct {
	DraftID             string               `json:"draft_id" jsonschema:"draft to plan (sdr_...)"`
	Stages              []apiv1.RolloutStage `json:"stages,omitempty" jsonschema:"cumulative stages ending at 100 percent; node_ids are canaries released first; default one stage of 100"`
	Manual              bool                 `json:"manual,omitempty" jsonschema:"stages would advance only through eridian_delivery_rollout_action advance"`
	BakeSeconds         int                  `json:"bake_seconds,omitempty" jsonschema:"wait after a complete stage before the next"`
	StageTimeoutSeconds int                  `json:"stage_timeout_seconds,omitempty"`
	MaxFailedNodes      int                  `json:"max_failed_nodes,omitempty" jsonschema:"failures tolerated before the rollout pauses"`
	Disconnected        string               `json:"disconnected,omitempty" jsonschema:"skip (default) or wait for released nodes that are offline"`
}

// PublishPreview is what publishing a draft does.
type PublishPreview struct {
	Draft    apiv1.ServiceDraft    `json:"draft"`
	Preview  apiv1.ServicePreview  `json:"preview"`
	Strategy apiv1.RolloutStrategy `json:"strategy"`
	// Plan is the controller's dry run of the rollout: the nodes each
	// stage releases.
	Plan apiv1.RolloutPlan `json:"plan"`
}

// RolloutActionIn acts on a service's rollout.
type RolloutActionIn struct {
	ServiceID        string `json:"service_id" jsonschema:"service ID (svc_...)"`
	Action           string `json:"action"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the rollout is still at this revision"`
	AllowUnprotect   bool   `json:"allow_unprotect,omitempty"`
	Confirm          string `json:"confirm,omitempty"`
}

// UnpublishIn deletes a service.
type UnpublishIn struct {
	ServiceID        string `json:"service_id" jsonschema:"service ID (svc_...)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the service is still at this revision"`
	AllowUnprotect   bool   `json:"allow_unprotect,omitempty"`
	Confirm          string `json:"confirm,omitempty"`
}

// UnpublishPreview is what unpublishing stops.
type UnpublishPreview struct {
	Service apiv1.Service           `json:"service"`
	Targets apiv1.ServiceResolution `json:"targets"`
	Zones   []apiv1.ZoneRoute       `json:"zones,omitempty"`
}

// PurgeIn purges a service's edge cache.
type PurgeIn struct {
	ServiceID string   `json:"service_id" jsonschema:"service ID (svc_...)"`
	Paths     []string `json:"paths,omitempty" jsonschema:"exact request paths (including the service path prefix)"`
	Prefixes  []string `json:"prefixes,omitempty" jsonschema:"request path prefixes"`
	All       bool     `json:"all,omitempty" jsonschema:"purge every cached entry"`
	Confirm   string   `json:"confirm,omitempty"`
}

// PurgePreview is what a purge invalidates.
type PurgePreview struct {
	Service apiv1.Service           `json:"service"`
	Request apiv1.CachePurgeRequest `json:"request"`
	// Effect is the controller's dry run (scope, next sequence, folding).
	Effect apiv1.CachePurgePreview `json:"effect"`
}

// ---- registration ----

// ServiceListOutput is a page of services with their live rates.
type ServiceListOutput struct {
	Items      []apiv1.Service              `json:"items"`
	NextCursor string                       `json:"next_cursor,omitempty"`
	HasMore    bool                         `json:"has_more"`
	Rates      map[string]apiv1.ServiceRate `json:"rates" jsonschema:"by service ID: requests per second and egress (bytes/s) over the last five minutes; absent: no usage reported"`
}

func serviceList(ctx context.Context, c *mcpserver.Call, in ListIn) (ServiceListOutput, error) {
	n, err := mcpserver.PageLimit(in.Limit)
	if err != nil {
		return ServiceListOutput{}, err
	}
	q := url.Values{"limit": {strconv.Itoa(n)}}
	if in.Cursor != "" {
		q.Set("after", in.Cursor)
	}
	var p apiv1.ServicePage
	if err := get(ctx, c, "/api/v1/services", q, &p); err != nil {
		return ServiceListOutput{}, err
	}
	if p.Rates == nil {
		p.Rates = map[string]apiv1.ServiceRate{}
	}
	return ServiceListOutput{Items: orEmpty(p.Items), NextCursor: p.NextCursor, HasMore: p.NextCursor != "", Rates: p.Rates}, nil
}

func (m *module) services(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_services", Title: "List services", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true, Schema: mcpserver.PageSchema,
		Description: "List published services (domains, path prefix, origin, targets, owner, revision) visible to the credential's owner, with the " +
			"live request rate and egress of each that reported usage (rates). " +
			"Customer-scoped owners see only their customers' services. Paginated: pass next_cursor back as cursor."}, serviceList)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_service", Title: "Service detail", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true,
		Description: "Show one service with its placement (each target node's state and whether it serves), its latest rollout, " +
			"optionally per-node drift (drift; redeliver with eridian_delivery_drift_reconcile) and the edge cache purge sequence and " +
			"history (purges), and its zone routes when the credential holds cluster.read."}, m.serviceDetail)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_drafts", Title: "List drafts", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true, Schema: mcpserver.PageSchema,
		Description: "List service drafts (proposed specs not yet published), optionally of one service. Paginated."},
		func(ctx context.Context, c *mcpserver.Call, in DraftsIn) (mcpserver.Page[apiv1.ServiceDraft], error) {
			q := url.Values{}
			if in.ServiceID != "" {
				if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
					return mcpserver.Page[apiv1.ServiceDraft]{}, err
				}
				q.Set("service_id", in.ServiceID)
			}
			return mcpserver.ListControllerPage[apiv1.ServiceDraft](ctx, c.Controller, "/api/v1/drafts", q, in.Cursor, in.Limit)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_draft_preview", Title: "Preview a draft", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true,
		Description: "Validate a draft and preview it: every blocking problem and warning, the fields that change, and per node " +
			"whether it starts, stops or keeps receiving the service."},
		func(ctx context.Context, c *mcpserver.Call, in DraftIn) (DraftView, error) {
			d, err := loadDraft(ctx, c, in.DraftID)
			if err != nil {
				return DraftView{}, err
			}
			return draftView(ctx, c, d)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_draft_save", Title: "Write a service draft", Group: g,
		Permissions: []string{permServiceEdit}, Idempotent: false,
		Description: "Create or edit a service draft and return its preview. Drafts change nothing that is served; publish them with " +
			"eridian_delivery_publish. Start from a service (service_id: its current spec), an existing draft (draft_id) or nothing " +
			"(new service); fields you set replace the base, lists replace whole lists, clear resets fields. Origins: a share " +
			"(share_id, origin_path) or proxy endpoints (origin_kind proxy with endpoints: upstream url/host_header or object " +
			"bucket/region/key_prefix with auth_ref naming a stored origin credential; optional health_check and cache). Switching " +
			"between share and proxy needs origin_kind explicitly; health_check, cache and tls change only the fields given. " +
			"Edge settings, each optional and partial in the same way: compression, headers (with hsts), cors, signed_urls, access (IP and country " +
			"rules), rate_limit, rules (path rules, first match wins; replaces the list), access_log, cache.negative; clear takes each of them. " +
			"delivery: mode files (default) or site (a web application behind a proxy origin: every method, cookies and logins pass; " +
			"max_body_bytes; dns keeps the domains' A/AAAA records on the serving edges; endpoints[].host_from_client sends the visitor's host); " +
			"clear takes delivery and delivery.dns. Site mode needs cache.default_ttl_seconds 0 and no cache.share, and no zone route. " +
			"Settings not mentioned are kept. becomes_public in the answer says what publishing would open. Guide topics: edge-access, " +
			"edge-content, access-logs, site-mode.",
		Schema: schemas(enumOf("listeners", "http", "https"), enumOf("clear", draftClearable...), draftOriginSchema, draftEdgeSchema, draftSiteSchema)}, m.draftSave)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_draft_delete", Title: "Delete a draft", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "Delete a draft. The published service (if any) is not affected."},
		func(ctx context.Context, c *mcpserver.Call, in DraftDeleteIn) (Deleted, error) {
			if err := validID(in.DraftID, apiv1.PrefixDraft, "draft_id"); err != nil {
				return Deleted{}, err
			}
			var d apiv1.ServiceDraft
			if err := get(ctx, c, "/api/v1/drafts/"+esc(in.DraftID), nil, &d); err != nil {
				return Deleted{}, err
			}
			if err := expect(apiv1.ResourceServiceDraft, d.ID, in.ExpectedRevision, d.Revision); err != nil {
				return Deleted{}, err
			}
			if err := send(ctx, c, http.MethodDelete, "/api/v1/drafts/"+esc(d.ID), d.Revision, nil, nil); err != nil {
				return Deleted{}, err
			}
			return Deleted{Kind: string(apiv1.ResourceServiceDraft), ID: d.ID, Deleted: true}, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_rollout_preview", Title: "Preview rollout stages", Group: g,
		Permissions: []string{permServiceRead}, ReadOnly: true,
		Description: "Dry-run a staged rollout of a draft with a strategy (stages with percentages and canary node_ids, manual or bake " +
			"seconds, stage timeout, failure tolerance, offline-node policy): the frozen node plan the rollout would get, computed by the " +
			"controller's planner from the current fleet. Returns per stage the nodes it releases and the cumulative count, each node's " +
			"stage (named canaries marked), and valid=false with blocked=<reason> when publishing would be refused. Nothing is stored; " +
			"publish with eridian_delivery_publish using the same strategy.",
		Schema: enumOf("disconnected", string(apiv1.DisconnectedSkip), string(apiv1.DisconnectedWait))},
		func(ctx context.Context, c *mcpserver.Call, in RolloutPreviewIn) (apiv1.RolloutPlan, error) {
			if err := validID(in.DraftID, apiv1.PrefixDraft, "draft_id"); err != nil {
				return apiv1.RolloutPlan{}, err
			}
			p := PublishIn{Stages: in.Stages, Manual: in.Manual, BakeSeconds: in.BakeSeconds, StageTimeoutSeconds: in.StageTimeoutSeconds,
				MaxFailedNodes: in.MaxFailedNodes, Disconnected: in.Disconnected}
			strat, err := p.strategy()
			if err != nil {
				return apiv1.RolloutPlan{}, err
			}
			return rolloutPlan(ctx, c, in.DraftID, strat)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_publish", Title: "Publish a draft", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "Activate a valid draft with a staged rollout: the service takes the new spec and released nodes start serving it " +
			"(nodes leaving the targets stop). Two steps: without confirm returns the impact (fields changed, nodes added/removed/updated, " +
			"stages) and a confirmation code; call again with confirm=<code> after the user approved. A draft that removes signed URLs or " +
			"access rules fails with details.reason unprotect and says what becomes public; repeat with allow_unprotect true only if the user agrees. " +
			"New protection is complete only when the rollout is complete, so publish it in one stage.",
		Schema: schemas(confirmSchema, unprotectSchema, enumOf("disconnected", string(apiv1.DisconnectedSkip), string(apiv1.DisconnectedWait)))}, m.publish)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_rollout_action", Title: "Control a rollout", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "Advance, pause, resume or roll back a service's rollout. pause applies at once; advance, resume and rollback " +
			"return the impact and a confirmation code first (call again with confirm=<code>). Rollback restores the previous spec on every node at once. " +
			"A rollback that removes signed URLs or access rules fails with details.reason unprotect and says what becomes public; repeat with " +
			"allow_unprotect true only if the user agrees.",
		Schema: schemas(confirmSchema, unprotectSchema, enumOf("action", "advance", "pause", "resume", "rollback"))}, m.rolloutAction)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_unpublish", Title: "Unpublish a service", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "Delete a service: every edge stops serving its domains (at the latest after its policy TTL on partitioned edges). " +
			"Replicated content is not deleted. Returns the impact (serving nodes, zone routes) and a confirmation code; call again with confirm=<code>. " +
			"When another service would then answer paths this one protects, it fails with details.reason unprotect and says which; repeat with " +
			"allow_unprotect true only if the user agrees.",
		Schema: schemas(confirmSchema, unprotectSchema)}, m.unpublish)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_purge", Title: "Purge edge cache", Group: g,
		Permissions: []string{permServiceEdit}, Destructive: true,
		Description: "Invalidate cached entries of a proxy service on every edge (exact paths, path prefixes, or all); edges refetch from " +
			"the origin, which raises origin load. Returns the impact and a confirmation code; call again with confirm=<code>.",
		Schema: confirmSchema}, m.purge)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_delivery_drift_reconcile", Title: "Redeliver to drifted nodes", Group: g,
		Permissions: []string{permServiceEdit},
		Description: "Re-send a service's current configuration to the nodes that drifted (connected, no error, still not on the " +
			"expected revision after the grace period). Nothing about the service changes; nodes already in sync are untouched. " +
			"Returns the drift and a confirmation code first; call again with confirm=<code>. The result lists the nodes redelivered.",
		Schema: confirmSchema}, m.driftReconcile)
	m.edgeTools(r)
	m.siteDNS(r)
}

func (m *module) driftReconcile(ctx context.Context, c *mcpserver.Call, in DriftReconcileIn) (Change[apiv1.ServiceDrift, apiv1.ServiceDrift], error) {
	type out = Change[apiv1.ServiceDrift, apiv1.ServiceDrift]
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return out{}, err
	}
	p := "/api/v1/services/" + esc(in.ServiceID) + "/drift"
	var d apiv1.ServiceDrift
	if err := get(ctx, c, p, nil, &d); err != nil {
		return out{}, err
	}
	d.Nodes = orEmpty(d.Nodes)
	var drifted []string
	for _, n := range d.Nodes {
		if n.State == apiv1.DriftDrifted {
			drifted = append(drifted, n.NodeID)
		}
	}
	imp := Impact{Action: "redeliver service " + d.ServiceID + " to its drifted nodes",
		Summary: []string{fmt.Sprintf("%d node(s) in sync, %d drifted at revision %d", d.InSync, d.Drifted, d.Revision)}}
	if len(drifted) == 0 {
		imp.Summary = append(imp.Summary, "no node is drifted now: nothing would be redelivered")
	} else {
		imp.Summary = append(imp.Summary, "redelivers to "+strings.Join(drifted, ", "))
	}
	return run(ctx, m, c, in.Confirm, plan[apiv1.ServiceDrift, apiv1.ServiceDrift]{
		impact: imp, preview: d,
		bind: []any{d.ServiceID, d.Revision, drifted},
		apply: func(ctx context.Context, _ string) (apiv1.ServiceDrift, error) {
			var res apiv1.ServiceDrift
			err := post(ctx, c, p+"/reconcile", 0, nil, &res)
			return res, err
		}})
}

// ---- handlers ----

func (m *module) serviceDetail(ctx context.Context, c *mcpserver.Call, in ServiceIn) (ServiceDetail, error) {
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return ServiceDetail{}, err
	}
	var out ServiceDetail
	p := "/api/v1/services/" + esc(in.ServiceID)
	if err := get(ctx, c, p, nil, &out.Service); err != nil {
		return ServiceDetail{}, err
	}
	if err := get(ctx, c, p+"/targets", nil, &out.Targets); err != nil {
		return ServiceDetail{}, err
	}
	var ro apiv1.ServiceRollout
	if err := get(ctx, c, p+"/rollout", nil, &ro); err == nil {
		out.Rollout = &ro
	} else if !notFound(err) {
		return ServiceDetail{}, err
	}
	if in.Drift {
		var d apiv1.ServiceDrift
		if err := get(ctx, c, p+"/drift", nil, &d); err != nil {
			return ServiceDetail{}, err
		}
		out.Drift = &d
	}
	if in.Purges {
		var sc apiv1.ServiceCache
		if err := get(ctx, c, p+"/purges", nil, &sc); err != nil {
			return ServiceDetail{}, err
		}
		out.Cache = &sc
	}
	zones, note, err := serviceZones(ctx, c, in.ServiceID)
	if err != nil {
		return ServiceDetail{}, err
	}
	out.Zones = zones
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	return out, nil
}

// serviceZones lists the zone routes of a service when the credential may
// read them.
func serviceZones(ctx context.Context, c *mcpserver.Call, serviceID string) ([]apiv1.ZoneRoute, string, error) {
	if !c.Has(permClusterRead) {
		return nil, "zone routes not shown: the credential lacks cluster.read", nil
	}
	q := url.Values{"service_id": {serviceID}}
	p, err := mcpserver.ListControllerPage[apiv1.ZoneRoute](ctx, c.Controller, "/api/v1/zones", q, "", mcpserver.MaxPageLimit)
	if err != nil {
		return nil, "", err
	}
	note := ""
	if p.HasMore {
		note = fmt.Sprintf("only the first %d zone routes are shown", mcpserver.MaxPageLimit)
	}
	return p.Items, note, nil
}

func draftView(ctx context.Context, c *mcpserver.Call, d loadedDraft) (DraftView, error) {
	v := DraftView{Draft: d.ServiceDraft}
	if err := get(ctx, c, "/api/v1/drafts/"+esc(d.ID)+"/preview", nil, &v.Preview); err != nil {
		return DraftView{}, err
	}
	v.Preview.Problems, v.Preview.Changes, v.Preview.Targets = orEmpty(v.Preview.Problems), orEmpty(v.Preview.Changes), orEmpty(v.Preview.Targets)
	var err error
	if v.BecomesPublic, err = draftOpens(ctx, c, &d.ServiceDraft, &v.Preview); err != nil {
		return DraftView{}, err
	}
	if len(d.unknown) > 0 {
		v.Notes = append(v.Notes, unknownNote(d.unknown))
	}
	v.Notes = append(v.Notes, siteNotes(&d.Spec)...)
	switch {
	case v.Preview.Stale:
		v.Next = "The service changed since this draft was written: call eridian_delivery_draft_save with draft_id and rebase=true, then preview again."
	case !v.Preview.Valid && onlyLoading(v.Preview.Problems):
		v.Next = "Nothing to fix: servers are still loading the country database, which this saved draft makes them do. Wait a few minutes, then call " +
			"eridian_delivery_draft_preview again and publish when it is valid."
	case !v.Preview.Valid:
		v.Next = "Fix the error problems with eridian_delivery_draft_save (draft_id), then publish."
	case len(v.BecomesPublic) > 0:
		v.Next = "Valid, but publishing it removes protection. Show becomes_public to the user; only if they agree, call eridian_delivery_publish draft_id=" +
			d.ID + " with allow_unprotect true (it previews the impact first)."
	default:
		v.Next = "Valid. Publish with eridian_delivery_publish draft_id=" + d.ID + " (it previews the impact first)."
	}
	return v, nil
}

func unknownNote(fields []string) string {
	return "the controller is newer than this MCP server; kept unchanged but not shown here: " + strings.Join(fields, ", ")
}

// rollbackOpens says what rolling ro back makes public, and warns about
// country rules that come back.
func rollbackOpens(ctx context.Context, c *mcpserver.Call, ro *apiv1.ServiceRollout, imp *Impact) ([]string, error) {
	var cur apiv1.Service
	if err := get(ctx, c, "/api/v1/services/"+esc(ro.ServiceID), nil, &cur); err != nil {
		if notFound(err) { // rolled back before: the controller says so
			return nil, nil
		}
		return nil, err
	}
	var opens []string
	if ro.Previous != nil {
		opens = publicTexts(lostProtection(&cur.EdgeFeatures, &ro.Previous.EdgeFeatures), &cur, &ro.Previous.EdgeFeatures)
		for _, w := range apiv1.WeakerAccess(cur.Access, ro.Previous.Access) {
			imp.Warnings = append(imp.Warnings, "this change weakens the protection: "+w.Text)
		}
		if ro.Previous.Access.Countries() && !cur.Access.Countries() {
			imp.Warnings = append(imp.Warnings, "the previous version has country rules: servers without the country database answer 503 until it is loaded")
		}
	}
	more, err := uncovered(ctx, c, &cur, ro.Previous)
	return append(opens, more...), err
}

// specOf is the request that reproduces s.
func specOf(s apiv1.Service) apiv1.ServiceRequest {
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: s.Name, Description: s.Description, Domains: s.Domains,
		PathPrefix: s.PathPrefix, Listeners: s.Listeners, Origin: s.Origin, Targets: s.Targets, IndexDocument: s.IndexDocument,
		PolicyTTLSeconds: s.PolicyTTLSeconds, CustomerID: s.CustomerID, Cache: s.Cache, TLS: s.TLS, Delivery: s.Delivery.Clone(), EdgeFeatures: s.EdgeFeatures}
}

// patch applies the set fields of in to spec.
func (in *DraftSaveIn) patch(spec *apiv1.ServiceRequest) error {
	spec.Schema = apiv1.SchemaServiceRequest
	if in.Name != "" {
		spec.Name = in.Name
	}
	if in.Description != "" {
		spec.Description = in.Description
	}
	if in.Domains != nil {
		spec.Domains = in.Domains
	}
	if in.PathPrefix != "" {
		spec.PathPrefix = in.PathPrefix
	}
	if in.Listeners != nil {
		spec.Listeners = make([]apiv1.ListenerKind, len(in.Listeners))
		for i, l := range in.Listeners {
			spec.Listeners[i] = apiv1.ListenerKind(l)
		}
	}
	if err := in.patchOrigin(spec); err != nil {
		return err
	}
	if err := in.patchDelivery(spec); err != nil {
		return err
	}
	if err := in.patchEdge(spec); err != nil {
		return err
	}
	for _, f := range []struct {
		in  []string
		out *[]string
	}{{in.SiteIDs, &spec.Targets.SiteIDs}, {in.GroupIDs, &spec.Targets.GroupIDs}, {in.NodeIDs, &spec.Targets.NodeIDs},
		{in.ExcludeNodeIDs, &spec.Targets.ExcludeNodeIDs}} {
		if f.in != nil {
			*f.out = f.in
		}
	}
	if in.IndexDocument != "" {
		spec.IndexDocument = in.IndexDocument
	}
	if in.PolicyTTLSeconds != 0 {
		spec.PolicyTTLSeconds = in.PolicyTTLSeconds
	}
	if in.CustomerID != "" {
		spec.CustomerID = in.CustomerID
	}
	for _, f := range in.Clear {
		switch f {
		case "description":
			spec.Description = ""
		case "origin_path":
			spec.Origin.Path = ""
		case "index_document":
			spec.IndexDocument = ""
		case "customer_id":
			spec.CustomerID = ""
		case "health_check":
			spec.Origin.HealthCheck = nil
		case "cache":
			spec.Cache = nil
		case "cache.share":
			if spec.Cache != nil {
				c := *spec.Cache
				c.Share = nil
				spec.Cache = &c
			}
		case "tls":
			spec.TLS = nil
		}
	}
	return nil
}

func (m *module) draftSave(ctx context.Context, c *mcpserver.Call, in DraftSaveIn) (DraftView, error) {
	var (
		spec  apiv1.ServiceRequest
		raw   map[string]any // the base spec as the controller sent it (nil: new service)
		cur   loadedDraft
		owner string // the owner before the change ("" new service)
	)
	switch {
	case in.DraftID != "":
		var err error
		if cur, err = loadDraft(ctx, c, in.DraftID); err != nil {
			return DraftView{}, err
		}
		if in.ServiceID != "" && in.ServiceID != cur.ServiceID {
			return DraftView{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "draft %s changes service %s, not %s", cur.ID, cur.ServiceID, in.ServiceID).WithField("service_id")
		}
		if err := expect(apiv1.ResourceServiceDraft, cur.ID, in.ExpectedRevision, cur.Revision); err != nil {
			return DraftView{}, err
		}
		spec, raw, owner = cur.Spec, cur.raw, cur.Spec.CustomerID
	case in.ServiceID != "":
		if in.ExpectedRevision != 0 || in.Rebase {
			return DraftView{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected_revision and rebase apply when editing a draft (draft_id)").WithField("draft_id")
		}
		if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
			return DraftView{}, err
		}
		var err error
		if spec, raw, err = loadServiceSpec(ctx, c, in.ServiceID); err != nil {
			return DraftView{}, err
		}
		owner = spec.CustomerID
	default:
		if in.ExpectedRevision != 0 || in.Rebase {
			return DraftView{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected_revision and rebase apply when editing a draft (draft_id)").WithField("draft_id")
		}
		spec = apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest}
	}
	// The document before the edit, for mergeSettings.
	base, err := toTree(spec)
	if err != nil {
		return DraftView{}, apiv1.Wrap(apiv1.CodeInternal, err, "encode draft")
	}
	kind := originKind(spec.Origin)
	if err := in.patch(&spec); err != nil {
		return DraftView{}, err
	}
	if spec.CustomerID != owner || (in.DraftID == "" && in.ServiceID == "") {
		if err := checkCustomerScope(c, spec.CustomerID, "customer_id"); err != nil {
			return DraftView{}, err
		}
	}
	merged, err := mergedSpec(raw, base, kind, &spec)
	if err != nil {
		return DraftView{}, err
	}
	req := draftRequest{Schema: apiv1.SchemaServiceDraftRequest, Spec: merged}
	var d loadedDraft
	if in.DraftID != "" {
		if in.Rebase {
			var sv apiv1.Service
			if err := get(ctx, c, "/api/v1/services/"+esc(cur.ServiceID), nil, &sv); err != nil {
				if notFound(err) {
					return DraftView{}, apiv1.NewError(apiv1.CodeInvalidArgument, "rebase: the draft is for a new service").WithField("rebase")
				}
				return DraftView{}, err
			}
			req.BaseRevision = sv.Revision
		}
		d, err = writeDraft(ctx, c, http.MethodPut, "/api/v1/drafts/"+esc(cur.ID), cur.Revision, req, &spec)
	} else {
		req.ServiceID = in.ServiceID
		d, err = writeDraft(ctx, c, http.MethodPost, "/api/v1/drafts", 0, req, &spec)
	}
	if err != nil {
		return DraftView{}, err
	}
	return draftView(ctx, c, d)
}

func (in *PublishIn) strategy() (apiv1.RolloutStrategy, error) {
	s := apiv1.RolloutStrategy{Stages: in.Stages, Manual: in.Manual, BakeSeconds: in.BakeSeconds,
		StageTimeoutSeconds: in.StageTimeoutSeconds, MaxFailedNodes: in.MaxFailedNodes, Disconnected: apiv1.DisconnectedPolicy(in.Disconnected)}
	s.Normalize()
	return s, s.Validate()
}

func (m *module) publish(ctx context.Context, c *mcpserver.Call, in PublishIn) (Change[PublishPreview, apiv1.ServiceRollout], error) {
	type out = Change[PublishPreview, apiv1.ServiceRollout]
	if err := validID(in.DraftID, apiv1.PrefixDraft, "draft_id"); err != nil {
		return out{}, err
	}
	strat, err := in.strategy()
	if err != nil {
		return out{}, err
	}
	d, err := loadDraft(ctx, c, in.DraftID)
	if err != nil {
		return out{}, err
	}
	v, err := draftView(ctx, c, d)
	if err != nil {
		return out{}, err
	}
	pv := v.Preview
	if pv.Stale {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "draft %s is based on revision %d but service %s is at revision %d; rebase it with eridian_delivery_draft_save (rebase=true) and review again",
			d.ID, pv.BaseRevision, pv.ServiceID, pv.CurrentRevision).WithField("draft_id").WithDetail("reason", "draft_stale")
	}
	var errs, warns []string
	for _, p := range pv.Problems {
		msg := p.Message
		if p.Field != "" {
			msg = p.Field + ": " + msg
		}
		if p.Severity == apiv1.SeverityError {
			errs = append(errs, msg)
		} else {
			warns = append(warns, msg)
		}
	}
	if !pv.Valid || len(errs) > 0 {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "draft %s cannot be published: %s", d.ID, strings.Join(errs, "; ")).
			WithField("draft_id").WithDetail("reason", "draft_invalid")
	}
	what := "update service " + pv.ServiceID + fmt.Sprintf(" from revision %d", pv.CurrentRevision)
	if pv.CurrentRevision == 0 {
		what = "publish new service " + pv.ServiceID
	}
	s := pv.Summary
	imp := Impact{Action: what + " (draft " + d.ID + ", spec " + d.Spec.Name + ")", Disruptive: true, Warnings: warns,
		Summary: []string{
			"changed fields: " + strings.Join(orDash(pv.Changes), ", "),
			fmt.Sprintf("nodes: %d start serving, %d stop, %d get the new spec, %d unchanged; %d serving afterwards", s.Add, s.Remove, s.Update, s.Unchanged, s.ServingAfter),
			"rollout: " + describeStrategy(strat),
		}}
	if len(d.Spec.Domains) > 0 {
		imp.Summary = append(imp.Summary, "domains: "+strings.Join(d.Spec.Domains, ", "))
	}
	if s.ServingAfter == 0 {
		imp.Warnings = append(imp.Warnings, "no node will serve the service after this change")
	}
	// The controller's dry run of the rollout: which nodes each stage releases.
	rp, err := rolloutPlan(ctx, c, d.ID, strat)
	if err != nil {
		return out{}, err
	}
	imp.Summary = append(imp.Summary, "stages: "+describeStages(rp))
	if rp.Blocked != "" {
		imp.Warnings = append(imp.Warnings, "the controller would refuse this rollout: "+rp.Blocked)
	}
	// Bound in node order: the preview's order is not part of the impact.
	tg := make([]string, len(pv.Targets))
	for i, t := range pv.Targets {
		tg[i] = t.NodeID + "=" + string(t.Change)
	}
	slices.Sort(tg)
	changes := slices.Clone(pv.Changes)
	slices.Sort(changes)
	if p := pv.Protection; p != nil && len(p.Added) > 0 {
		imp.Summary = append(imp.Summary, "adds protection: "+strings.Join(p.Added, ", ")+"; it is complete only when the rollout is complete")
	}
	imp.Warnings = append(imp.Warnings, rp.Warnings...)
	for _, p := range pv.Problems {
		if p.Details["reason"] == apiv1.ReasonProtectionWeakened {
			imp.Warnings = append(imp.Warnings, p.Message)
		}
	}
	if len(d.unknown) > 0 {
		imp.Warnings = append(imp.Warnings, unknownNote(d.unknown))
	}
	opens := v.BecomesPublic
	if err := guardUnprotect(&imp, opens, in.AllowUnprotect); err != nil {
		return out{}, err
	}
	return run(ctx, m, c, in.Confirm, plan[PublishPreview, apiv1.ServiceRollout]{
		impact: imp, preview: PublishPreview{Draft: d.ServiceDraft, Preview: pv, Strategy: strat, Plan: rp},
		bind: []any{d.ID, d.Revision, pv.ServiceID, pv.CurrentRevision, changes, pv.Summary, tg, strat, rp.Stages, opens},
		apply: func(ctx context.Context, _ string) (apiv1.ServiceRollout, error) {
			var ro apiv1.ServiceRollout
			err := sendChange(ctx, c, http.MethodPost, "/api/v1/drafts/"+esc(d.ID)+"/rollout", d.Revision,
				apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: strat}, &ro, opens)
			return ro, err
		}})
}

// rolloutPlan asks the controller which nodes each stage of a rollout of
// draft id with strat would release (nothing is stored).
func rolloutPlan(ctx context.Context, c *mcpserver.Call, id string, strat apiv1.RolloutStrategy) (apiv1.RolloutPlan, error) {
	var p apiv1.RolloutPlan
	err := post(ctx, c, "/api/v1/drafts/"+esc(id)+"/rollout/preview", 0,
		apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: strat}, &p)
	if err == nil && p.Nodes == nil {
		p.Nodes = []apiv1.RolloutPlanNode{}
	}
	return p, err
}

// describeStages renders a plan's stage cuts, e.g.
// "10% releases 1 node (1 of 8) -> 100% releases 7 nodes (8 of 8)".
func describeStages(p apiv1.RolloutPlan) string {
	total := len(p.Nodes)
	parts := make([]string, len(p.Stages))
	for i, st := range p.Stages {
		noun := "nodes"
		if st.Nodes == 1 {
			noun = "node"
		}
		parts[i] = fmt.Sprintf("%d%% releases %d %s (%d of %d)", st.Percent, st.Nodes, noun, st.Cumulative, total)
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " -> ")
}

func orDash(s []string) []string {
	if len(s) == 0 {
		return []string{"none"}
	}
	return s
}

func describeStrategy(s apiv1.RolloutStrategy) string {
	parts := make([]string, len(s.Stages))
	for i, st := range s.Stages {
		parts[i] = fmt.Sprintf("%d%%", st.Percent)
		if len(st.NodeIDs) > 0 {
			parts[i] += fmt.Sprintf(" (+%d named nodes first)", len(st.NodeIDs))
		}
	}
	mode := "stages advance automatically"
	if s.Manual {
		mode = "stages advance manually"
	} else if s.BakeSeconds > 0 {
		mode += fmt.Sprintf(" after %ds bake", s.BakeSeconds)
	}
	return fmt.Sprintf("%s; %s; stage timeout %ds; pause after %d failed nodes; offline nodes: %s",
		strings.Join(parts, " -> "), mode, s.StageTimeoutSeconds, s.MaxFailedNodes+1, s.Disconnected)
}

func (m *module) rolloutAction(ctx context.Context, c *mcpserver.Call, in RolloutActionIn) (Change[apiv1.ServiceRollout, apiv1.ServiceRollout], error) {
	type out = Change[apiv1.ServiceRollout, apiv1.ServiceRollout]
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return out{}, err
	}
	var ro apiv1.ServiceRollout
	p := "/api/v1/services/" + esc(in.ServiceID) + "/rollout"
	if err := get(ctx, c, p, nil, &ro); err != nil {
		return out{}, err
	}
	if err := expect(apiv1.ResourceServiceRollout, ro.ServiceID, in.ExpectedRevision, ro.Revision); err != nil {
		return out{}, err
	}
	if !ro.State.Active() && in.Action != "rollback" {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "the rollout of %s is %s; only an active rollout can %s", ro.ServiceID, ro.State, in.Action).
			WithField("action")
	}
	pr := ro.Progress
	progress := fmt.Sprintf("now %s at stage %d of %d: %d applied, %d applying, %d pending, %d failed, %d offline",
		ro.State, ro.Stage+1, len(ro.Strategy.Stages), pr.Applied, pr.Applying, pr.Pending, pr.Failed, pr.Disconnected)
	imp := Impact{Action: in.Action + " the rollout of " + ro.ServiceID, Disruptive: in.Action != "pause", Summary: []string{progress}}
	switch in.Action {
	case "pause":
		imp.Summary = append(imp.Summary, "no further stage is released; released nodes keep the new spec")
	case "advance":
		imp.Summary = append(imp.Summary, "releases the next stage now: its nodes switch to revision "+fmt.Sprint(ro.ToRevision))
	case "resume":
		imp.Summary = append(imp.Summary, "stages continue to release (automatically unless the rollout is manual)")
	case "rollback":
		if ro.FromRevision == 0 {
			imp.Summary = append(imp.Summary, "the new service is unpublished on every node at once")
		} else {
			imp.Summary = append(imp.Summary, fmt.Sprintf("every node returns to the previous spec (revision %d) at once", ro.FromRevision))
		}
	default:
		return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", in.Action).WithField("action")
	}
	var opens []string
	if in.Action == "rollback" {
		var err error
		if opens, err = rollbackOpens(ctx, c, &ro, &imp); err != nil {
			return out{}, err
		}
		if err := guardUnprotect(&imp, opens, in.AllowUnprotect); err != nil {
			return out{}, err
		}
	}
	return run(ctx, m, c, in.Confirm, plan[apiv1.ServiceRollout, apiv1.ServiceRollout]{
		impact: imp, preview: ro, direct: in.Action == "pause",
		bind: []any{ro.ServiceID, ro.Revision, in.Action, opens},
		apply: func(ctx context.Context, _ string) (apiv1.ServiceRollout, error) {
			var res apiv1.ServiceRollout
			err := sendChange(ctx, c, http.MethodPost, p+"/"+in.Action, ro.Revision, nil, &res, opens)
			return res, err
		}})
}

func (m *module) unpublish(ctx context.Context, c *mcpserver.Call, in UnpublishIn) (Change[UnpublishPreview, Deleted], error) {
	type out = Change[UnpublishPreview, Deleted]
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return out{}, err
	}
	var pv UnpublishPreview
	p := "/api/v1/services/" + esc(in.ServiceID)
	if err := get(ctx, c, p, nil, &pv.Service); err != nil {
		return out{}, err
	}
	if err := expect(apiv1.ResourceService, pv.Service.ID, in.ExpectedRevision, pv.Service.Revision); err != nil {
		return out{}, err
	}
	if err := get(ctx, c, p+"/targets", nil, &pv.Targets); err != nil {
		return out{}, err
	}
	zones, note, err := serviceZones(ctx, c, in.ServiceID)
	if err != nil {
		return out{}, err
	}
	pv.Zones = zones
	var delivered []string
	for _, t := range pv.Targets.Targets {
		if t.Delivered {
			delivered = append(delivered, t.NodeID)
		}
	}
	imp := Impact{Action: "unpublish service " + pv.Service.ID + " (" + pv.Service.Name + ")", Disruptive: true,
		Summary: []string{
			"domains stop being served: " + strings.Join(pv.Service.Domains, ", ") + " (path prefix " + pv.Service.PathPrefix + ")",
			fmt.Sprintf("%d nodes serving now, %d holding the binding; partitioned edges stop within %ds", pv.Targets.Serving, len(delivered), pv.Service.PolicyTTLSeconds),
			"replicated content and shares are not deleted",
		}}
	if note != "" {
		imp.Warnings = append(imp.Warnings, note)
	}
	if len(zones) > 0 {
		ids := make([]string, len(zones))
		for i, z := range zones {
			ids[i] = z.ID + " (" + z.Hostname + ")"
		}
		imp.Warnings = append(imp.Warnings, "zone routes still point at this service and will stop answering: "+strings.Join(ids, ", "))
	}
	opens, err := uncovered(ctx, c, &pv.Service, nil)
	if err != nil {
		return out{}, err
	}
	if err := guardUnprotect(&imp, opens, in.AllowUnprotect); err != nil {
		return out{}, err
	}
	return run(ctx, m, c, in.Confirm, plan[UnpublishPreview, Deleted]{
		impact: imp, preview: pv,
		bind: []any{pv.Service.ID, pv.Service.Revision, pv.Targets.Serving, delivered, opens},
		apply: func(ctx context.Context, _ string) (Deleted, error) {
			if err := sendChange(ctx, c, http.MethodDelete, p, pv.Service.Revision, nil, nil, opens); err != nil {
				return Deleted{}, err
			}
			return Deleted{Kind: string(apiv1.ResourceService), ID: pv.Service.ID, Deleted: true}, nil
		}})
}

func (m *module) purge(ctx context.Context, c *mcpserver.Call, in PurgeIn) (Change[PurgePreview, apiv1.CachePurge], error) {
	type out = Change[PurgePreview, apiv1.CachePurge]
	if err := validID(in.ServiceID, apiv1.PrefixService, "service_id"); err != nil {
		return out{}, err
	}
	req := apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, Paths: in.Paths, Prefixes: in.Prefixes, All: in.All}
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	var sv apiv1.Service
	p := "/api/v1/services/" + esc(in.ServiceID)
	if err := get(ctx, c, p, nil, &sv); err != nil {
		return out{}, err
	}
	// The controller's dry run (publish.PreviewPurge) is the one source of
	// the impact text, shared with the console (card PG4).
	var dry apiv1.CachePurgePreview
	if err := c.Controller.Call(ctx, mcpserver.Request{Method: http.MethodPost, Path: p + "/purges",
		Query: url.Values{"dry_run": {"1"}}, Body: req}, &dry); err != nil {
		return out{}, err
	}
	imp := Impact{Action: "purge the edge cache of " + sv.ID + " (" + sv.Name + ")", Disruptive: true,
		Summary: dry.Summary, Warnings: dry.Warnings}
	req.Paths, req.Prefixes = dry.Paths, dry.Prefixes
	return run(ctx, m, c, in.Confirm, plan[PurgePreview, apiv1.CachePurge]{
		impact: imp, preview: PurgePreview{Service: sv, Request: req, Effect: dry},
		bind: []any{sv.ID, sv.Revision, req},
		apply: func(ctx context.Context, _ string) (apiv1.CachePurge, error) {
			var res apiv1.CachePurge
			err := post(ctx, c, p+"/purges", 0, req, &res)
			return res, err
		}})
}
