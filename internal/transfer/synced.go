package transfer

import (
	"context"
	"time"
)

// syncedFresh is the least age a peer poll may have for Synced; slower
// poll intervals allow three of them.
const syncedFresh = time.Minute

// Synced reports whether this node has followed every sending peer of
// share up to moments ago and has no replication work left there, so what
// it holds is the share as its peers know it (contract v46 lists). Any
// doubt (peer offline, link disabled, never polled, not started) is false.
func (r *Replicator) Synced(ctx context.Context, share string) bool {
	select {
	case <-r.Ready():
	default:
		return false
	}
	snap, ok := r.Snapshots.Snapshot()
	if !ok {
		return false
	}
	for _, sh := range snap.Shares {
		if sh.ShareID != share || !sh.Role.Receives() {
			continue
		}
		// Polls first: one that finishes later may add work.
		r.mu.Lock()
		fresh := max(syncedFresh, 3*r.pollEvery)
		r.mu.Unlock()
		polled, err := r.st.polledSince(ctx, share, r.now().Add(-fresh))
		if err != nil {
			return false
		}
		for id := range sendingPeers(sh) {
			if !polled[id] {
				return false
			}
		}
		n, err := r.st.pendingCount(ctx, share)
		return err == nil && n == 0
	}
	return false
}

// polledSince lists the peers whose inventories were applied or confirmed
// current since t.
func (s *state) polledSince(ctx context.Context, share string, t time.Time) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id FROM peers WHERE share_id = ? AND synced_ns >= ?`, share, t.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
