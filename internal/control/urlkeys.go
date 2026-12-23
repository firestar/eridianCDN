package control

import (
	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Signing keys of signed URLs (package D, contract section 9.4). Snapshots
// carry references only; edges fetch the keys over the node listener.

// readURLKeys lists the stored signing keys (metadata only) by ID. Nothing
// can use one while signed URLs are not built.
func readURLKeys(r *store.ReadTx) (map[string]apiv1.NodeURLKey, error) { return nil, nil }

// urlKeyRefs lists the signing keys a node's delivered services use, in ID
// order. They are part of the snapshot hash, so a new revision of a key
// reaches the edges.
func urlKeyRefs(services []apiv1.NodeService, keys map[string]apiv1.NodeURLKey) []apiv1.NodeURLKey {
	return nil
}
