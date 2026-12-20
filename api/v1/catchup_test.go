package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleCatchup() *ShareCatchup {
	return &ShareCatchup{Files: 2, Bytes: 9 << 20, Chunks: 3, StagedFiles: 1, StagedBytes: 4 << 20, StagedChunks: 1,
		ReceivedChunks: 7, ResumedChunks: 1, SkippedVersions: 4,
		Active: []CatchupTransfer{{Path: "video/intro.mp4", Size: 12 << 20, Chunks: 3, ChunksDone: 2, ResumedChunks: 1,
			BytesDone: 8 << 20, From: fixedID(PrefixNode, 1), StartedAt: t0}},
		Top: []CatchupFile{{Path: "video/intro.mp4", Size: 12 << 20, Bytes: 4 << 20, Chunks: 1, StagedChunks: 2}}}
}

func TestShareCatchupGolden(t *testing.T) {
	seen := t0.Add(-10 * time.Minute)
	src, rcv := fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)
	c := sampleCatchup()
	doc := &ShareCatchupStatus{Schema: SchemaShareCatchup, ShareID: fixedID(PrefixShare, 4), ShareName: "web", GeneratedAt: t0,
		Totals:  CatchupTotals{Members: 2, Online: 1, Offline: 1, Files: 2, Bytes: 9 << 20, Chunks: 3, Staged: 4 << 20, VersionsBehind: 5},
		Sources: []CatchupSourceSeq{{NodeID: src, Name: "origin", IndexSeq: 42}}, Total: 2,
		Items: []CatchupMember{
			{NodeID: rcv, Name: "edge-2", ShareID: fixedID(PrefixShare, 4), ShareName: "web", Role: ShareReceiveOnly,
				Connectivity: ConnOffline, LastSeenAt: &seen, State: MemberActive, Status: CatchupOffline, ReportedAt: &seen,
				Catchup: c, VersionsBehind: 5, WillSkip: 4, Progress: 0.5,
				Changed: &CatchupChanged{Files: 1, Bytes: 12 << 20, Paths: []string{"video/intro.mp4"}}},
			{NodeID: src, Name: "origin", ShareID: fixedID(PrefixShare, 4), ShareName: "web", Role: ShareSendOnly,
				Connectivity: ConnOnline, LastSeenAt: &t0, State: MemberActive, Status: CatchupSending, ReportedAt: &t0, Progress: 1},
		}}
	checkGolden(t, "share_catchup.json", SchemaShareCatchup, doc, func() any { return &ShareCatchupStatus{} })
}

func TestShareCatchupValidate(t *testing.T) {
	if err := sampleCatchup().Validate("c"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(c *ShareCatchup){
		"negative":     func(c *ShareCatchup) { c.Bytes = -1 },
		"done>chunks":  func(c *ShareCatchup) { c.Active[0].ChunksDone = 4 },
		"resumed>done": func(c *ShareCatchup) { c.Active[0].ResumedChunks = 3 },
		"bytes>size":   func(c *ShareCatchup) { c.Top[0].Bytes = 13 << 20 },
		"bad path":     func(c *ShareCatchup) { c.Top[0].Path = "../x" },
		"bad from":     func(c *ShareCatchup) { c.Active[0].From = "x" },
		"too many": func(c *ShareCatchup) {
			for range MaxReportedCatchupFiles {
				c.Top = append(c.Top, c.Top[0])
			}
		},
		"bad source": func(c *ShareCatchup) { c.Sources = []CatchupSource{{NodeID: "nope"}} },
	}
	for name, mut := range cases {
		c := sampleCatchup()
		mut(c)
		if err := c.Validate("c"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Heartbeats carry it inside share reports.
	r := []ShareReport{{ShareID: fixedID(PrefixShare, 4), State: MemberActive, IndexSeq: 3, Catchup: &ShareCatchup{Files: -1}}}
	if err := validateShareReports(r); err == nil || !strings.Contains(err.(*Error).Field, "catchup") {
		t.Fatalf("report with bad catch-up: %v", err)
	}
	for _, s := range []CatchupStatus{CatchupCaughtUp, CatchupSyncing, CatchupBehind, CatchupOffline, CatchupSending, CatchupUnknown} {
		if !s.Valid() {
			t.Error(s)
		}
	}
}
