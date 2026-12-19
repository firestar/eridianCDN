// Package control is the agent-initiated control stream between nodes and
// the controller (card 08): heartbeats, versioned per-node cluster
// snapshots and their acknowledgments, node health and liveness, site and
// group membership, maintenance and drain.
//
// Wire: agents long-poll POST /node/v1/control on the controller's mutual-TLS
// node listener with a meridian.heartbeat/v1 document. The controller
// records liveness and health, then answers with meridian.control/v1 as soon
// as the node's desired snapshot revision differs from the revision the
// heartbeat acknowledged, or after wait_seconds. Every request is at once a
// heartbeat, an acknowledgment and the next poll, so one outbound HTTPS
// connection per node carries everything and works through proxies.
//
// Controller side (Service): desired revisions and content hashes live in
// control_nodes (migration 4) so revisions survive restarts and only move
// when a node's snapshot content changes. Snapshots are rebuilt whenever the
// event log advances (any resource write appends an event), so cards that add
// snapshot content only extend build. Liveness: online while heartbeats
// arrive within StaleAfter, then stale, then offline after OfflineAfter;
// transitions, agent restarts, status changes, rejected snapshots and drain
// completion are audited as node.* events. Heartbeat details are flushed
// in batches; transitions are written at once.
//
// Agent side (Agent): runs in every node process after node.enroll, uses the
// node certificate, persists the last applied snapshot under
// <data_dir>/node/control so it keeps operating on the last known state
// through partitions and restarts, and reconnects with capped, jittered
// backoff forever.
package control
