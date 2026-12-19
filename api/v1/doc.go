// Package v1 holds Meridian's version 1 wire contracts: the JSON documents
// exchanged between the controller, agents, lookup and edge roles, and the
// console API client.
//
// Compatibility rules for every type in this package:
//
//   - Each top-level document carries a "schema" field such as
//     "meridian.node/v1". The suffix is the major version.
//   - Within a major version only additive changes are allowed: new optional
//     fields and new enum values. Readers ignore unknown fields so a newer
//     controller can talk to an older agent during a rolling upgrade.
//   - Removing or renaming a field, changing its type or meaning, or tightening
//     validation requires a new major version (a new package, api/v2).
//   - Timestamps are RFC 3339 in UTC. Hashes are "<algorithm>:<lowercase hex>".
//     Paths inside shares are relative, slash-separated and clean.
//
// The golden documents in testdata/ pin the wire format; a test fails if a
// change would alter how an existing document encodes.
package v1

// APIVersion is the HTTP path segment for this API version (/api/v1/...).
const APIVersion = "v1"
