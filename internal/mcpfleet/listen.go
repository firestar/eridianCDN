package mcpfleet

import (
	"context"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Listen address tools (card ST5) over /api/v1/settings/listen: the
// controller's API and node listeners, public URL and node URL. A change
// is applied as a trial with automatic revert: the old listeners stay
// until every changed listener saw its client reconnect and the change is
// confirmed. Node listeners (listen.* keys) are node settings: use
// eridian_settings_set with document server, group or node_defaults.

// Listen change actions.
const (
	ListenApply   = "apply"
	ListenConfirm = "confirm"
	ListenRevert  = "revert"
	// ListenClosePrevious closes the previous node listener kept open for
	// servers that have not moved yet (ST5 follow-up).
	ListenClosePrevious = "close_previous"
)

// ListenGetInput takes no arguments.
type ListenGetInput struct{}

// ListenChangeInput is a listen change, or a decision on the pending trial.
type ListenChangeInput struct {
	Action string `json:"action" jsonschema:"apply (start a trial of new values), confirm (keep the pending trial), revert (drop it) or close_previous (close the previous node listener still open for servers that have not moved)"`
	// Values are the complete new values (apply).
	Values *apiv1.ListenValues `json:"values,omitempty" jsonschema:"apply: the complete values (read them with eridian_listen and change what you need)"`
	// TimeoutSeconds bounds the trial (apply).
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"apply: seconds to reconnect and confirm before the trial reverts (15-900, default 120)"`
	TrialID        string `json:"trial_id,omitempty" jsonschema:"confirm/revert: the pending trial's id; close_previous: retiring.trial_id (from eridian_listen)"`
	Mode           string `json:"mode,omitempty"`
	Confirmation   string `json:"confirmation,omitempty"`
}

// ListenImpact is what a listen change would do.
type ListenImpact struct {
	Action     string                  `json:"action"`
	Current    apiv1.ListenValues      `json:"current" jsonschema:"values in effect now"`
	Proposed   *apiv1.ListenValues     `json:"proposed,omitempty"`
	Validation *apiv1.ListenValidation `json:"validation,omitempty" jsonschema:"apply: bind test, port conflicts, overrides, servers that follow"`
	Pending    *apiv1.ListenTrial      `json:"pending,omitempty" jsonschema:"confirm/revert: the trial and what it still waits for"`
	Retiring   *apiv1.ListenRetiring   `json:"retiring,omitempty" jsonschema:"close_previous: the previous node listener and the servers that have not moved yet"`
}

func (m *module) listen(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_listen", Title: "Show listen addresses", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "The controller's listen addresses: stored, effective (the listen_override file wins), the configuration file's seed, " +
			"addresses bound now, the pending trial with what it waits for, the endpoint nodes are told, history, and node listener " +
			"trials servers reported with the controller's and peer servers' reachability probes, and the previous node listener still " +
			"open for servers that have not moved yet (node listeners are node settings listen.*: change them with eridian_settings_set).",
	}, func(ctx context.Context, c *mcpserver.Call, in ListenGetInput) (apiv1.ListenSettings, error) {
		var v apiv1.ListenSettings
		err := get(ctx, c, "/api/v1/settings/listen", nil, &v)
		return v, err
	})
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_listen_change", Title: "Change listen addresses", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		Description: "Change the controller's listen addresses safely: apply starts a trial (the new listeners open next to the old ones, " +
			"nodes get the new URL first) that reverts by itself unless confirmed in time; confirm keeps it once every changed listener saw " +
			"its client reconnect (an API listener change must be confirmed on the new address, normally from the console); revert drops it. " +
			"After a node listener change the previous one stays open until every server moved; close_previous closes it now (servers not " +
			"moved yet lose the controller). Changing public_url or the node listener signs every console user out. Preview first (default): " +
			"shows the validation; apply with the confirmation after the user approves.",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "action", ListenApply, ListenConfirm, ListenRevert, ListenClosePrevious)
			maxLen(in, 64, "trial_id")
			modeSchema(in)
		},
	}, m.listenChange)
}

func (m *module) listenChange(ctx context.Context, c *mcpserver.Call, in ListenChangeInput) (ChangeResult[ListenImpact, apiv1.ListenSettings], error) {
	type R = ChangeResult[ListenImpact, apiv1.ListenSettings]
	const tool = "eridian_listen_change"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	switch in.Action {
	case ListenApply:
		if in.Values == nil {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "apply needs values").WithField("values")
		}
		if in.TrialID != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "apply takes no trial_id").WithField("trial_id")
		}
	case ListenConfirm, ListenRevert, ListenClosePrevious:
		if in.TrialID == "" {
			return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s needs trial_id", in.Action).WithField("trial_id")
		}
		if in.Values != nil {
			return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s takes no values", in.Action).WithField("values")
		}
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be apply, confirm, revert or close_previous").WithField("action")
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	var cur apiv1.ListenSettings
	if err := get(ctx, c, "/api/v1/settings/listen", nil, &cur); err != nil {
		return R{}, err
	}
	imp := ListenImpact{Action: in.Action, Current: cur.Effective, Pending: cur.Pending}
	out := R{Mode: mode, RequiresConfirmation: true}
	change := apiv1.ListenChange{Schema: apiv1.SchemaListenChange, TimeoutSeconds: in.TimeoutSeconds}
	switch in.Action {
	case ListenApply:
		change.Values = *in.Values
		imp.Proposed = in.Values
		var v apiv1.ListenValidation
		if err := send(ctx, c, http.MethodPost, "/api/v1/settings/listen/validate", 0, change, &v); err != nil {
			return R{}, err
		}
		imp.Validation = &v
		for _, ch := range v.Checks {
			if ch.Warning || !ch.OK {
				out.Warnings = append(out.Warnings, ch.Name+": "+ch.Message)
			}
		}
		out.Disruptive = true
		out.DisruptiveReasons = []string{"opens new controller listeners and tells every server the new controller URL; " +
			"reverts by itself unless confirmed in time"}
		if v.Reauth {
			out.DisruptiveReasons = append(out.DisruptiveReasons, "confirming signs every console user out")
		}
	case ListenConfirm:
		if cur.Pending == nil || cur.Pending.ID != in.TrialID {
			return R{}, apiv1.Errorf(apiv1.CodeNotFound, "listen trial %s is not pending", in.TrialID).WithField("trial_id")
		}
		out.Disruptive = true
		out.DisruptiveReasons = []string{"closes the old controller listeners"}
		if !cur.Pending.Ready {
			out.Warnings = append(out.Warnings, cur.Pending.Waiting...)
		}
	case ListenRevert:
		if cur.Pending == nil || cur.Pending.ID != in.TrialID {
			return R{}, apiv1.Errorf(apiv1.CodeNotFound, "listen trial %s is not pending", in.TrialID).WithField("trial_id")
		}
	case ListenClosePrevious:
		if cur.Retiring == nil || cur.Retiring.TrialID != in.TrialID {
			return R{}, apiv1.Errorf(apiv1.CodeNotFound, "no previous node listener of listen change %s is open", in.TrialID).WithField("trial_id")
		}
		imp.Retiring = cur.Retiring
		if len(cur.Retiring.Pending) > 0 {
			out.Disruptive = true
			out.DisruptiveReasons = []string{"closes the previous node listener: servers that have not moved yet lose the controller " +
				"until their controller_url is updated"}
		}
	}
	out.Impact = imp
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil && out.Disruptive {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	var res apiv1.ListenSettings
	switch in.Action {
	case ListenApply:
		err = send(ctx, c, http.MethodPost, "/api/v1/settings/listen", 0, change, &res)
	case ListenClosePrevious:
		err = send(ctx, c, http.MethodPost, "/api/v1/settings/listen/close-previous", 0,
			apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: in.TrialID}, &res)
	default:
		err = send(ctx, c, http.MethodPost, "/api/v1/settings/listen/"+in.Action, 0,
			apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: in.TrialID}, &res)
	}
	if err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	if in.Action == ListenApply && res.Pending != nil {
		out.Next = "Trial " + res.Pending.ID + " started; it reverts at " + res.Pending.Deadline.Format("15:04:05Z07:00") +
			" unless confirmed. Check eridian_listen until ready, then confirm (an API listener or public URL change can only be kept " +
			"from the console on " + res.Pending.ConfirmURL + ", signed in there; MCP cannot keep it)."
	}
	return out, nil
}
