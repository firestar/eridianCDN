// Package enroll handles node enrollment: single-use invitations, identity
// confirmation (api/v1.NodeIdentity.Fingerprint), mutual TLS certificates,
// rotation and revocation. New nodes start pending with delivery held.
// Incoming (agent calls back) is card 07; Meridian-initiated SSH/WinRM and
// push to preinstalled agents is card 22 (internal/enroll/remote), which
// ends in the same invitation callback.
//
// Controller side: Service (lifecycle "controller.enroll") owns the cluster
// CA in <data_dir>/controller/ca, the operator API (Routes) and the node
// listener endpoints (NodeRoutes, served with ServerTLSConfig on
// controller.node_listen). Later node-listener endpoints wrap handlers in
// RequireNode / AuthenticateNode.
//
// Node side: Client (lifecycle "node.enroll", CLI `meridian enroll`) keeps
// the key, certificate and pinned CA in <data_dir>/node/identity and exposes
// TLSConfig for other controller connections.
package enroll
