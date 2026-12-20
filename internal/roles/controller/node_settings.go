package controller

import (
	"context"
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/shares"
)

// ConfigImporter handles a node's configuration-file report (card ST3,
// control.Options.ConfigReported): node setting seeds are imported once
// into the node's record (agentsettings.Service.Import) and legacy
// agent.roots entries become share memberships (send_only: the folder
// is indexed and offered to peers, as agent.roots did; operators may
// change the role in the console). A share that does not exist, or a
// node already in the share, is left alone.
type ConfigImporter struct {
	Agent  *agentsettings.Service
	Shares *shares.Service
	Log    *slog.Logger
}

// Reported implements control.Options.ConfigReported.
func (c *ConfigImporter) Reported(ctx context.Context, nodeID string, rep apiv1.NodeConfigReport) {
	ctx = context.WithoutCancel(ctx)
	if c.Agent != nil && len(rep.FileSettings) > 0 {
		if _, err := c.Agent.Import(ctx, nodeID, rep); err != nil {
			c.Log.Warn("node settings import from the configuration file failed; retried with the next change", "node_id", nodeID, "err", err)
		}
	}
	if c.Shares == nil {
		return
	}
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: apiv1.SettingsImportActor}
	for _, r := range rep.Roots {
		if _, err := c.Shares.GetMember(ctx, r.ShareID, nodeID); err == nil {
			continue // already a member: nothing to import
		} else if apiv1.CodeOf(err) != apiv1.CodeNotFound {
			c.Log.Warn("legacy agent.roots import: membership lookup failed", "node_id", nodeID, "share_id", r.ShareID, "err", err)
			continue
		}
		_, err := c.Shares.PutMember(ctx, actor, r.ShareID, nodeID, 0, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: apiv1.ShareSendOnly, Path: r.Path})
		switch {
		case err == nil:
			c.Log.Info("legacy agent.roots entry imported as a share membership", "node_id", nodeID, "share_id", r.ShareID)
		case apiv1.CodeOf(err) == apiv1.CodeNotFound:
			// The share does not exist (any more): keep the file entry.
		default:
			c.Log.Warn("legacy agent.roots import failed", "node_id", nodeID, "share_id", r.ShareID, "err", err)
		}
	}
}
