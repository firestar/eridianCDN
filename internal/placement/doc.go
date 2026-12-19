// Package placement decides which share members keep which files (card
// 12): full replication, or a bounded number of copies per zone (site)
// chosen by rendezvous hashing of (node ID, path) over the eligible,
// available receiving members, filtered by site and group. It is pure:
// the controller uses it for placement status and capacity plans, every
// node uses it (internal/transfer) to decide what to fetch, where to
// fetch it from and which surplus copies it may drop once the designated
// holders are verified.
package placement
