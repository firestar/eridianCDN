package mcpdelivery

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// OriginCredentialsIn takes no arguments.
type OriginCredentialsIn struct{}

// originCredentials registers eridian_origin_credentials (card ST3):
// stored origin.s3 credentials (metadata only: name, revision, services
// using them, edges holding them), the file credential names edges still
// report and import requests. eridian_credential_change creates, rotates
// and imports them (credentials.secret_write).
func (m *module) originCredentials(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_origin_credentials", Title: "Origin credentials", Group: mcpserver.GroupDelivery,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "List object-storage credentials for proxy origins stored on the controller (kind origin.s3): name, ID, revision, " +
			"the services that use each (credential_ref = ID or name) and the edges it is delivered to. Also the edge.origin_credentials " +
			"names edges still hold in local files (candidates for \"import from edge\") and import requests. Metadata only: keys are never " +
			"returned. Create and rotate them with eridian_credential_change (kind origin.s3) and import an edge's local file with its " +
			"action import_origin; both need a credential granted credentials.secret_write."},
		func(ctx context.Context, c *mcpserver.Call, _ OriginCredentialsIn) (apiv1.OriginCredentialList, error) {
			var out apiv1.OriginCredentialList
			err := get(ctx, c, "/api/v1/origin-credentials/stored", nil, &out)
			return out, err
		})
}
