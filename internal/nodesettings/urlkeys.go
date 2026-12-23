package nodesettings

import (
	"context"
	"sort"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign"
)

// URLKeySource is the controller side of signing keys (control.Agent).
type URLKeySource interface {
	FetchURLKeys(ctx context.Context, ids []string) (apiv1.URLKeyBundle, error)
}

// URLKeys holds the signing keys of an edge's services with signed URLs
// (contract v47 section 9.4), in memory only: never on disk, never logged.
// The zero value holds none.
type URLKeys struct {
	mu   sync.RWMutex
	keys map[string]heldKey
}

type heldKey struct {
	revision uint64
	key      []byte
}

// URLKey returns the key of credential id (publish.URLKeys).
func (k *URLKeys) URLKey(id string) ([]byte, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	h, ok := k.keys[id]
	return h.key, ok
}

// keep drops every key that want does not list at its revision, and returns
// the IDs still to fetch.
func (k *URLKeys) keep(want map[string]uint64) (fetch []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for id, h := range k.keys {
		if want[id] != h.revision {
			delete(k.keys, id)
		}
	}
	for id := range want {
		if _, ok := k.keys[id]; !ok {
			fetch = append(fetch, id)
		}
	}
	sort.Strings(fetch)
	return fetch
}

func (k *URLKeys) add(id string, revision uint64, key []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = map[string]heldKey{}
	}
	k.keys[id] = heldKey{revision: revision, key: key}
}

// syncURLKeys drops the signing keys refs no longer names and fetches the
// ones not held; it reports whether some are still missing (retried).
func (a *Applier) syncURLKeys(ctx context.Context, refs []apiv1.NodeURLKey) bool {
	if a.URLKeys == nil {
		return false
	}
	want := map[string]uint64{}
	for _, r := range refs {
		want[r.ID] = r.Revision
	}
	ids := a.URLKeys.keep(want)
	if len(ids) == 0 || a.URLKeySource == nil {
		return false
	}
	b, err := a.URLKeySource.FetchURLKeys(ctx, ids)
	if err != nil {
		a.log().Warn("signing keys not fetched; retrying", "err", err)
		return true
	}
	got := 0
	for _, m := range b.Keys {
		// An older revision is another key; a newer one comes with the next
		// snapshot.
		if rev, ok := want[m.ID]; !ok || m.Revision != rev {
			continue
		}
		key, err := urlsign.ParseKey(m.Key)
		if err != nil {
			a.log().Warn("the controller sent an unusable signing key", "credential", m.ID)
			continue
		}
		a.URLKeys.add(m.ID, m.Revision, key)
		got++
	}
	a.log().Info("signing keys held in memory", "fetched", got, "missing", len(ids)-got)
	return got < len(ids)
}
