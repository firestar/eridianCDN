// Package tenancy enforces customer ownership of services, domains and share
// links, meters usage per customer and applies quota actions (card 19).
//
// Controller only. Customers are versioned resources of kind "customer";
// metering and quota state live in the tenancy_* tables (store migration
// 5). The publish service calls CheckService inside its write transaction
// so ownership is enforced atomically with every service write;
// internal/control reads Blocked when it builds snapshots, so suspended
// customers' services reach edges with NodeService.Suspended set.
package tenancy
