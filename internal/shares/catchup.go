package shares

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Catch-up (PG7): per share and member, how far a server is behind its
// sources and what it still has to fetch, from the members' heartbeat
// reports (ShareReport.Catchup and IndexSeq). Nothing is stored: an
// offline member keeps the figures it reported last, and the controller
// adds how far the sources moved since (versions behind, files the
// sources changed after it was last seen).

// Connectivity gives a node's live connectivity and last heartbeat
// (control.Service.Connectivity). Options.Reports implementing it is used;
// otherwise members with a report count as online.
type Connectivity interface {
	Connectivity(nodeID string) (apiv1.Connectivity, time.Time)
}

// reportCache loads each node's reports once per request.
type reportCache struct {
	src  Reports
	reps map[string]map[string]apiv1.ShareReport
	at   map[string]time.Time
}

func (c *reportCache) get(node string) (map[string]apiv1.ShareReport, time.Time) {
	if c.src == nil {
		return nil, time.Time{}
	}
	if r, ok := c.reps[node]; ok {
		return r, c.at[node]
	}
	r, at := c.src.ShareReports(node)
	c.reps[node], c.at[node] = r, at
	return r, at
}

func (s *Service) newReportCache() *reportCache {
	return &reportCache{src: s.opts.Reports, reps: map[string]map[string]apiv1.ShareReport{}, at: map[string]time.Time{}}
}

// catchupShare is one share with its members and their node names.
type catchupShare struct {
	share   apiv1.Share
	members []apiv1.ShareMember
	names   map[string]string
}

func loadCatchupShare(r *store.ReadTx, id string) (catchupShare, error) {
	sh, err := loadShare(r, id)
	if err != nil {
		return catchupShare{}, err
	}
	ms, err := shareMembers(r, id)
	if err != nil {
		return catchupShare{}, err
	}
	names := map[string]string{}
	for _, m := range ms {
		if n, err := loadNode(r, m.NodeID); err == nil {
			names[m.NodeID] = n.Name
		}
	}
	return catchupShare{share: sh, members: ms, names: names}, nil
}

// ShareCatchup is GET /api/v1/shares/{id}/catchup: every member's row,
// most behind first; with nodeID only that member's, with every reported
// remaining file.
func (s *Service) ShareCatchup(ctx context.Context, shareID, nodeID string) (apiv1.ShareCatchupStatus, error) {
	out := apiv1.ShareCatchupStatus{Schema: apiv1.SchemaShareCatchup, ShareID: shareID, Items: []apiv1.CatchupMember{}, Sources: []apiv1.CatchupSourceSeq{}}
	if err := validID(shareID, apiv1.PrefixShare, "id"); err != nil {
		return out, err
	}
	if nodeID != "" {
		if err := validID(nodeID, apiv1.PrefixNode, "node_id"); err != nil {
			return out, err
		}
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var cs catchupShare
	if err := st.View(ctx, func(r *store.ReadTx) error {
		cs, err = loadCatchupShare(r, shareID)
		return err
	}); err != nil {
		return out, err
	}
	now := time.Now().UTC()
	rows, sources := s.catchupRows(cs, s.newReportCache(), nodeID, now)
	out.ShareName, out.GeneratedAt, out.Sources = cs.share.Name, now, sources
	out.Totals = catchupTotals(rows)
	out.Total = len(rows)
	if len(rows) > apiv1.MaxListedCatchupMembers {
		rows = rows[:apiv1.MaxListedCatchupMembers]
	}
	out.Items = rows
	if nodeID != "" && len(rows) == 0 {
		return out, apiv1.Errorf(apiv1.CodeNotFound, "node %s is not a member of share %s", nodeID, shareID).
			WithDetail("kind", string(apiv1.ResourceShareMember)).WithDetail("resource_id", apiv1.ShareMemberID(nodeID, shareID))
	}
	return out, nil
}

// NodeCatchup is GET /api/v1/nodes/{id}/catchup: node id's row in each of
// its shares, most behind first.
func (s *Service) NodeCatchup(ctx context.Context, nodeID string) (apiv1.NodeCatchupStatus, error) {
	out := apiv1.NodeCatchupStatus{Schema: apiv1.SchemaNodeCatchup, NodeID: nodeID, Connectivity: apiv1.ConnUnknown, Items: []apiv1.CatchupMember{}}
	if err := validID(nodeID, apiv1.PrefixNode, "id"); err != nil {
		return out, err
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var shares []catchupShare
	if err := st.View(ctx, func(r *store.ReadTx) error {
		if _, err := r.Get(apiv1.ResourceNode, nodeID); err != nil {
			return err
		}
		ms, err := nodeMembers(r, nodeID)
		if err != nil {
			return err
		}
		for _, m := range ms {
			cs, err := loadCatchupShare(r, m.ShareID)
			if err != nil {
				if apiv1.CodeOf(err) == apiv1.CodeNotFound {
					continue
				}
				return err
			}
			shares = append(shares, cs)
		}
		return nil
	}); err != nil {
		return out, err
	}
	now := time.Now().UTC()
	out.GeneratedAt = now
	out.Connectivity, out.LastSeenAt = s.connectivity(nodeID, nil)
	cache := s.newReportCache()
	for _, cs := range shares {
		rows, _ := s.catchupRows(cs, cache, nodeID, now)
		out.Items = append(out.Items, rows...)
	}
	sortCatchup(out.Items)
	return out, nil
}

// connectivity returns node's connectivity and last heartbeat; without a
// Connectivity source a node with reports counts as online.
func (s *Service) connectivity(node string, reps map[string]apiv1.ShareReport) (apiv1.Connectivity, *time.Time) {
	if c, ok := s.opts.Reports.(Connectivity); ok {
		conn, at := c.Connectivity(node)
		if at.IsZero() {
			return conn, nil
		}
		return conn, &at
	}
	if reps != nil {
		return apiv1.ConnOnline, nil
	}
	return apiv1.ConnUnknown, nil
}

func sends(r apiv1.ShareRole) bool { return r == apiv1.ShareReadWrite || r == apiv1.ShareSendOnly }

// catchupSrc is a sending member's index sequence and reported files.
type catchupSrc struct {
	seq   uint64
	files []apiv1.FileVersion
}

// catchupRows builds the rows of cs's members (only nodeID's when set,
// then with every reported remaining file) and the share's sources.
func (s *Service) catchupRows(cs catchupShare, cache *reportCache, nodeID string, now time.Time) ([]apiv1.CatchupMember, []apiv1.CatchupSourceSeq) {
	srcs := map[string]catchupSrc{}
	sources := []apiv1.CatchupSourceSeq{}
	for _, m := range cs.members {
		if !sends(m.Role) {
			continue
		}
		reps, _ := cache.get(m.NodeID)
		rep, ok := reps[cs.share.ID]
		if !ok {
			continue
		}
		srcs[m.NodeID] = catchupSrc{seq: rep.IndexSeq, files: rep.FileVersions}
		sources = append(sources, apiv1.CatchupSourceSeq{NodeID: m.NodeID, Name: cs.names[m.NodeID], IndexSeq: rep.IndexSeq})
	}
	full := nodeID != ""
	var rows []apiv1.CatchupMember
	for _, m := range cs.members {
		if full && m.NodeID != nodeID {
			continue
		}
		reps, at := cache.get(m.NodeID)
		rep, has := reps[cs.share.ID]
		row := apiv1.CatchupMember{NodeID: m.NodeID, Name: cs.names[m.NodeID], ShareID: cs.share.ID, ShareName: cs.share.Name,
			Role: m.Role, State: apiv1.MemberPending, Status: apiv1.CatchupUnknown}
		row.Connectivity, row.LastSeenAt = s.connectivity(m.NodeID, reps)
		if has {
			row.State = rep.State
			if !at.IsZero() {
				t := at
				row.ReportedAt = &t
			}
		}
		away := row.Connectivity == apiv1.ConnOffline || row.Connectivity == apiv1.ConnStale
		if has && rep.Catchup != nil && m.Role.Receives() {
			c := *rep.Catchup
			applied := map[string]uint64{}
			for _, x := range c.Sources {
				applied[x.NodeID] = x.Seq
			}
			for id, sx := range srcs {
				if id == m.NodeID {
					continue
				}
				// Only sources this member applied before: a source it
				// never synced with would count its whole history.
				if a, ok := applied[id]; ok && sx.seq > a {
					row.VersionsBehind = max(row.VersionsBehind, sx.seq-a)
				}
			}
			c.Sources = nil
			if !full && len(c.Top) > apiv1.MaxListedCatchupFiles {
				c.Top = c.Top[:apiv1.MaxListedCatchupFiles]
			}
			if away {
				// Transfers in its last report stopped with the connection;
				// what they fetched is in staging.
				c.Active = nil
			}
			row.Catchup = &c
			var changedChunks int64
			if away && row.LastSeenAt != nil {
				row.Changed, changedChunks = changedSince(rep.FileVersions, srcs, m.NodeID, *row.LastSeenAt, full)
				known := int64(0)
				if row.Changed != nil {
					known = row.Changed.Files
				}
				if row.VersionsBehind > uint64(known) {
					row.WillSkip = row.VersionsBehind - uint64(known)
				}
			}
			row.Progress = catchupProgress(&c, changedChunks, row.VersionsBehind)
		}
		switch {
		case m.Role == apiv1.ShareSendOnly:
			row.Status, row.Progress = apiv1.CatchupSending, 1
		case away:
			row.Status = apiv1.CatchupOffline
		case row.Catchup == nil:
			row.Status = apiv1.CatchupUnknown
		case len(row.Catchup.Active) > 0:
			row.Status = apiv1.CatchupSyncing
		case row.Catchup.Files > 0 || row.VersionsBehind > 0:
			row.Status = apiv1.CatchupBehind
		default:
			row.Status = apiv1.CatchupCaughtUp
		}
		rows = append(rows, row)
	}
	sortCatchup(rows)
	slices.SortFunc(sources, func(a, b apiv1.CatchupSourceSeq) int { return strings.Compare(a.NodeID, b.NodeID) })
	return rows, sources
}

// catchupProgress is the fetched share of the known work: staged chunks
// (refreshed every 10s) or, when more, the chunks running transfers have
// verified (live; they are staged too), over everything staged or left
// at the last refresh plus the files changed since an offline member was
// seen (so its bar does not claim it is done). Running transfers count
// as known work too: at the start of a burst the 10s figures can still
// say nothing is left while chunks already flow, and the bar must not
// read 100% then. While a transfer runs the result stays below 1, and
// so it does while the member is behind its sources (versionsBehind):
// the changes it lacks are not counted yet, so with no totals the bar
// reads 0, not done.
func catchupProgress(c *apiv1.ShareCatchup, changedChunks int64, versionsBehind uint64) float64 {
	var live, liveTotal int64
	for _, t := range c.Active {
		live += int64(t.ChunksDone)
		liveTotal += int64(t.Chunks)
	}
	total := max(c.StagedChunks+c.Chunks+changedChunks, liveTotal)
	if total <= 0 {
		if len(c.Active) > 0 || versionsBehind > 0 {
			return 0
		}
		return 1
	}
	p := min(float64(max(c.StagedChunks, live))/float64(total), 1)
	if len(c.Active) > 0 || versionsBehind > 0 {
		p = min(p, 0.99)
	}
	return p
}

// changedSince lists the files the sources reported changed after since
// whose version differs from the member's last reported one (mine), and
// how many chunks they take.
func changedSince(mine []apiv1.FileVersion, srcs map[string]catchupSrc, self string, since time.Time, full bool) (*apiv1.CatchupChanged, int64) {
	have := map[string]string{}
	for _, fv := range mine {
		have[fv.Path] = fv.Hash
	}
	seen := map[string]bool{}
	type hit struct {
		path string
		size int64
		at   time.Time
	}
	var hits []hit
	for id, sx := range srcs {
		if id == self {
			continue
		}
		for _, fv := range sx.files {
			if fv.Kind != apiv1.KindFile || fv.Deleted || fv.ModTime == nil || !fv.ModTime.After(since) || seen[fv.Path] {
				continue
			}
			if h, ok := have[fv.Path]; ok && h == fv.Hash {
				continue
			}
			seen[fv.Path] = true
			hits = append(hits, hit{fv.Path, fv.Size, *fv.ModTime})
		}
	}
	if len(hits) == 0 {
		return nil, 0
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	out := &apiv1.CatchupChanged{}
	limit := apiv1.MaxListedCatchupFiles
	if full {
		limit = apiv1.MaxReportedCatchupFiles
	}
	var chunks int64
	for _, h := range hits {
		out.Files++
		out.Bytes += h.size
		cs := apiv1.ChunkSize(h.size)
		chunks += max((h.size+cs-1)/cs, 1)
		if len(out.Paths) < limit {
			out.Paths = append(out.Paths, h.path)
		}
	}
	return out, chunks
}

var catchupRank = map[apiv1.CatchupStatus]int{
	apiv1.CatchupSyncing: 0, apiv1.CatchupBehind: 1, apiv1.CatchupOffline: 2, apiv1.CatchupUnknown: 3,
	apiv1.CatchupCaughtUp: 4, apiv1.CatchupSending: 5,
}

func remaining(r apiv1.CatchupMember) int64 {
	if r.Catchup == nil {
		return 0
	}
	return r.Catchup.Bytes
}

// sortCatchup orders rows most behind first: by status, remaining bytes,
// versions behind, then name and IDs.
func sortCatchup(rows []apiv1.CatchupMember) {
	slices.SortStableFunc(rows, func(a, b apiv1.CatchupMember) int {
		if d := catchupRank[a.Status] - catchupRank[b.Status]; d != 0 {
			return d
		}
		if ra, rb := remaining(a), remaining(b); ra != rb {
			if ra > rb {
				return -1
			}
			return 1
		}
		if a.VersionsBehind != b.VersionsBehind {
			if a.VersionsBehind > b.VersionsBehind {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := strings.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return strings.Compare(a.ShareID, b.ShareID)
	})
}

func catchupTotals(rows []apiv1.CatchupMember) apiv1.CatchupTotals {
	t := apiv1.CatchupTotals{Members: len(rows)}
	for _, r := range rows {
		switch r.Connectivity {
		case apiv1.ConnOnline:
			t.Online++
		case apiv1.ConnOffline, apiv1.ConnStale:
			t.Offline++
		}
		switch r.Status {
		case apiv1.CatchupCaughtUp:
			t.CaughtUp++
		case apiv1.CatchupSyncing:
			t.Syncing++
		case apiv1.CatchupBehind:
			t.Behind++
		}
		if r.Catchup != nil {
			t.Files += r.Catchup.Files
			t.Bytes += r.Catchup.Bytes
			t.Chunks += r.Catchup.Chunks
			t.Staged += r.Catchup.StagedBytes
		}
		t.VersionsBehind = max(t.VersionsBehind, r.VersionsBehind)
	}
	return t
}

// catchupRoutes registers the PG7 endpoints (see Routes):
//
//	GET /api/v1/shares/{id}/catchup   eridian.share_catchup/v1 (node_id)
//	GET /api/v1/nodes/{id}/catchup    eridian.node_catchup/v1
//
// Shares and servers are infrastructure resources: cluster.read, which
// only infrastructure-scoped users hold (as every share route).
func (s *Service) catchupRoutes(mux *http.ServeMux, a *auth.Service) {
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterRead, handler(f))
	}
	mux.Handle("GET /api/v1/shares/{id}/catchup", read(func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.ShareCatchup(r.Context(), r.PathValue("id"), r.URL.Query().Get("node_id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("GET /api/v1/nodes/{id}/catchup", read(func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.NodeCatchup(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
}
