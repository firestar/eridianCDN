// Package routing implements zone routing (card 13).
//
// Controller side: Service manages zone routes (resource "zone",
// /api/v1/zones); Build turns routes, services, nodes and memberships into
// the snapshot content control.build delivers: NodeRoute for lookups,
// NodeService.edge_hosts / lookup_node_ids for edges.
//
// Node side: EdgeServer answers lookups on the agent peer listener with
// the edge's status and its share inventory (replica index). Lookup keeps
// a versioned local replica index (<data_dir>/node/routing.db) and edge
// health, both expiring, and answers zone requests with a 307 to a ready
// edge holding the file, choosing by strategy, local site first, then the
// route's one fallback site. Lookups redirect; they never proxy content
// and never contact the controller per request.
package routing
