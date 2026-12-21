package mcpfleet

import (
	"context"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Site exposure (card PD3): sites whose edges serve only clients on
// private networks. Lookups never send a public client to an internal
// edge, whatever the route's strategy; per-server and per-group
// overrides are eridian_reach_change's exposure.

// SiteExposureInput sets a site's exposure.
type SiteExposureInput struct {
	SiteID       string `json:"site_id" jsonschema:"the site (site_...)"`
	Exposure     string `json:"exposure" jsonschema:"public (default) or internal: internal edges only get clients on private networks"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// SiteExposureImpact is the site now and the exposure proposed.
type SiteExposureImpact struct {
	Current  apiv1.Site     `json:"current"`
	Exposure apiv1.Exposure `json:"exposure"`
}

func (m *module) siteExposure(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_site_exposure", Title: "Mark a site internal or public", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Description: "Set whether a site's edges are internal (only clients on private networks: RFC 1918, unique local, " +
			"loopback, link-local or 100.64/10 addresses) or public (default). Lookups never send a public client to an internal " +
			"edge under any routing strategy; a file only internal edges hold is 404 for public clients. Servers and groups can " +
			"override it (eridian_reach_change exposure). Everything else about the site is kept. Preview first (default).",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "exposure", string(apiv1.ExposurePublic), string(apiv1.ExposureInternal))
			maxLen(in, 64, "site_id")
			modeSchema(in)
		},
	}, m.siteExposureChange)
}

func (m *module) siteExposureChange(ctx context.Context, c *mcpserver.Call, in SiteExposureInput) (ChangeResult[SiteExposureImpact, apiv1.Site], error) {
	type R = ChangeResult[SiteExposureImpact, apiv1.Site]
	const tool = "eridian_site_exposure"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkID(in.SiteID, apiv1.PrefixSite, "site_id"); err != nil {
		return R{}, err
	}
	if e := apiv1.Exposure(in.Exposure); !e.Valid() {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "exposure must be public or internal, got %q", in.Exposure).WithField("exposure")
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	base := "/api/v1/sites/" + esc(in.SiteID)
	var cur apiv1.Site
	if err := get(ctx, c, base, nil, &cur); err != nil {
		return R{}, err
	}
	out := R{Mode: mode, RequiresConfirmation: true, Impact: SiteExposureImpact{Current: cur, Exposure: apiv1.Exposure(in.Exposure)}}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{"site": cur.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(false)
		return out, nil
	}
	rev := cur.Revision
	if g != nil {
		rev = g.revs["site"]
	}
	// Keep the site as stored: a built-in location is not an override.
	req := apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: cur.Name, Description: cur.Description,
		Exposure: apiv1.Exposure(in.Exposure)}
	if cur.LocationSource == "override" {
		req.City, req.Latitude, req.Longitude = cur.City, cur.Latitude, cur.Longitude
	}
	var res apiv1.Site
	if err := send(ctx, c, http.MethodPut, base, rev, req, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	return out, nil
}
