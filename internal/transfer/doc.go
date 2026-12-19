// Package transfer replicates verified share content directly between
// nodes (card 10). Content never passes through the controller: the
// controller only lists each share's members and their peer listener
// addresses in the members' cluster snapshots (NodeShare.Peers).
//
// Server (sending members) answers authenticated peers on the agent peer
// listener over mutual TLS with node certificates issued by the cluster
// CA: inventories (full or delta), per-version manifests with a SHA-256
// per chunk, and chunks. Only indexed versions are served, and a file that
// changed on disk since indexing is refused as source_changed.
//
// Replicator (receiving members, "agent.transfer") pulls sending peers'
// inventories into <data_dir>/node/transfer.db, keeps a durable queue of
// paths to evaluate and downloads chosen versions with bounded
// concurrency. Downloads are staged inside the share root under
// inventory.PartialPrefix (never indexed), resume from the longest
// verified chunk prefix after interruptions or restarts, are checked chunk
// by chunk and in full, refuse to start without enough free disk and
// observe the share's schedule, pause and bandwidth limits (per transfer
// and per node, both directions). A verified file gets the source's mode
// and mtime and is renamed over the destination only if the local file is
// still the one the decision was based on.
package transfer
