package mcpfleet

import (
	"context"
	"net/http"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

type FleetHealthInput struct {
	Connectivity string `json:"connectivity,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

type RetryReachableInput struct {
	NodeIDs      []string `json:"node_ids,omitempty" jsonschema:"Limit retry to these nodes. Empty targets every non-decommissioned node."`
	Mode         string   `json:"mode,omitempty"`
	Confirmation string   `json:"confirmation,omitempty"`
}

type RetryImpact struct {
	All     bool     `json:"all"`
	NodeIDs []string `json:"node_ids,omitempty"`
	Change  string   `json:"change"`
}

func (m *module) health(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_fleet_health", Title: "Fleet health", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Page through live node health, connectivity, heartbeat, checks and configuration progress. Filter by connectivity.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "connectivity", connectivityEnum...)
		},
	}, func(ctx context.Context, c *mcpserver.Call, in FleetHealthInput) (mcpserver.Page[apiv1.NodeHealth], error) {
		q := url.Values{}
		setIf(q, "connectivity", in.Connectivity)
		return mcpserver.ListControllerPage[apiv1.NodeHealth](ctx, c.Controller, "/api/v1/node-health", q, in.Cursor, in.Limit)
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_node_actions", Title: "Node action history", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "Show pending and recent agent-side automation actions and their outcomes on one node, newest first.",
		Schema:      func(in *jsonschema.Schema) { maxLen(in, 64, "node_id") },
	}, func(ctx context.Context, c *mcpserver.Call, in NodeGetInput) (apiv1.NodeActionList, error) {
		var out apiv1.NodeActionList
		if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
			return out, err
		}
		err := get(ctx, c, "/api/v1/nodes/"+esc(in.NodeID)+"/actions", nil, &out)
		return out, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_config_retry_reachable", Title: "Retry pending configuration", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Rebuild configuration snapshots and wake online nodes that have not applied them. Preview scope then confirm. Apply reports retried nodes and skip reasons.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			n := apiv1.MaxConfigRetryNodes
			in.Properties["node_ids"].MaxItems = &n
		},
	}, m.retryReachable)
}

func (m *module) retryReachable(ctx context.Context, c *mcpserver.Call, in RetryReachableInput) (ChangeResult[RetryImpact, apiv1.ConfigRetryResult], error) {
	type R = ChangeResult[RetryImpact, apiv1.ConfigRetryResult]
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	req := apiv1.ConfigRetryRequest{Schema: apiv1.SchemaConfigRetryRequest, NodeIDs: in.NodeIDs}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	impact := RetryImpact{All: len(in.NodeIDs) == 0, NodeIDs: in.NodeIDs, Change: "Rebuild snapshots, then wake out-of-sync online nodes in scope. Offline, stale, unknown and synchronized nodes are skipped at apply time."}
	out, g, err := confirmOperation[RetryImpact, apiv1.ConfigRetryResult](m, c, "eridian_config_retry_reachable", req, mode, in.Confirmation, "pending configuration may take effect immediately", impact, nil)
	if err != nil || g == nil {
		return out, err
	}
	var result apiv1.ConfigRetryResult
	if err := send(ctx, c, http.MethodPost, "/api/v1/config/retry-reachable", 0, req, &result); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &result
	return out, nil
}
