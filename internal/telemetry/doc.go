// Package telemetry aggregates traffic, utilization, cache, latency,
// replication and directional link health into bounded local history
// (card 35).
//
// Nodes send cumulative counters since their agent boot in every
// heartbeat (api/v1 TelemetryReport); the controller's control stream
// hands them to Service.Observe, which never blocks: one pending report
// per node, newer replacing older (lossless for cumulative counters),
// bounded by MaxPending. Run turns differences into fixed buckets on the
// controller's clock (node timestamps only measure clock offset), keeps
// 24 hours in memory rings and persists them to
// <data_dir>/controller/telemetry.db so history and baselines survive
// controller restarts.
//
// Links are directional: the receiver of replication reports what it saw
// pulling from each peer, so A->B and B->A are separate series, each
// judged healthy/degraded/failing/idle over Window, and unknown when the
// receiving side's telemetry is missing. Site links aggregate node links
// by the sites at both ends.
package telemetry
