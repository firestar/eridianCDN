package controller

import (
	"context"
	"encoding/json"
	"maps"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/cloud"
)

// CloudWebListeners turns on the HTTPS listener of a cloud edge created
// with open_web: the server redirects public 443 to cloud.EdgeHTTPSPort,
// so the node gets listen.edge_tls on that port and edge.public_https_port
// 443 (redirects and Alt-Svc name the public port). Keys the server or
// an operator already set are kept; when both are set it writes nothing,
// so repeating it is harmless.
func CloudWebListeners(ctx context.Context, ags *agentsettings.Service, actor apiv1.Actor, nodeID string) error {
	if ags == nil || nodeID == "" {
		return nil
	}
	want := map[string]json.RawMessage{
		apiv1.NodeKeyListenEdgeTLS: json.RawMessage(strconv.Quote(":" + strconv.Itoa(cloud.EdgeHTTPSPort))),
		apiv1.NodeKeyHTTPSPort:     json.RawMessage("443"),
	}
	for attempt := 0; attempt < 3; attempt++ {
		cur, err := ags.GetNode(ctx, nodeID)
		if err != nil {
			return err
		}
		next := cur.Override
		next.Values = maps.Clone(next.Values)
		if next.Values == nil {
			next.Values = map[string]json.RawMessage{}
		}
		changed := false
		for k, v := range want {
			if _, ok := next.Values[k]; !ok {
				next.Values[k], changed = v, true
			}
		}
		if !changed {
			return nil
		}
		next.Schema, next.Note = apiv1.SchemaAgentSettings, "HTTPS listener for a cloud server with ports 80 and 443 open"
		err = ags.Put(ctx, actor, nodeID, false, cur.Override.Revision, next)
		if c := apiv1.CodeOf(err); c == apiv1.CodeRevisionMismatch || c == apiv1.CodeConflict {
			continue // the config import wrote meanwhile: read again
		}
		return err
	}
	return nil
}
