package v1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sampleTelemetryReport() *TelemetryReport {
	return &TelemetryReport{
		Edge:        &EdgeCounters{Requests: 1200, Bytes: 9 << 20, Errors: 3, LatencyMicros: 1200 * 4000},
		Cache:       &CacheCounters{Hits: 900, Misses: 100, Stale: 5, Revalidated: 7, Bypass: 12, Entries: 340, Bytes: 64 << 20},
		Replication: &ReplicationCounters{Files: 42, Bytes: 1 << 30, Failures: 2, CorruptChunks: 1, Active: 1},
		Disk:        &DiskGauge{FreeBytes: 200 << 30, TotalBytes: 500 << 30},
		Links: []LinkCounters{{PeerID: fixedID(PrefixNode, 2), Requests: 610, Failures: 4, Answered: 607, Bytes: 1 << 30,
			LatencyMicros: 607 * 12000, LastError: "peer node_x unreachable: connection refused"}},
	}
}

func sampleNodeTelemetry() *NodeTelemetry {
	last := t0.Add(9 * time.Minute)
	return &NodeTelemetry{Schema: SchemaNodeTelemetry, NodeID: fixedID(PrefixNode, 1), Range: Range1h, BucketSeconds: 300,
		LastSampleAt: &last, ClockOffsetMs: 1250, Points: []NodePoint{
			{At: t0, Requests: 120, Bytes: 1 << 20, Errors: 1, LatencyMs: 4.2, CacheHits: 90, CacheMisses: 10, CacheBypass: 2,
				ReplicatedFiles: 3, ReplicatedBytes: 3 << 20, DiskUsedRatio: 0.6, InFlight: 2},
			{At: t0.Add(5 * time.Minute), Missing: true},
		}}
}

func sampleLinkPage() *LinkHealthPage {
	last := t0.Add(time.Minute)
	return &LinkHealthPage{Schema: SchemaLinkHealthPage, Counts: LinkCounts{Healthy: 1, Failing: 1}, NextCursor: "bm9kZV9h",
		Items: []LinkHealth{
			{FromNodeID: fixedID(PrefixNode, 1), ToNodeID: fixedID(PrefixNode, 2), FromSiteID: fixedID(PrefixSite, 3), ToSiteID: fixedID(PrefixSite, 4),
				State: LinkHealthy, WindowSeconds: 900, Requests: 90, Bytes: 4 << 20, LatencyMs: 11.5, LastSampleAt: &last},
			{FromNodeID: fixedID(PrefixNode, 2), ToNodeID: fixedID(PrefixNode, 1), State: LinkFailing, Reason: "80 of 90 requests failed",
				WindowSeconds: 900, Requests: 90, Failures: 80, LastSampleAt: &last, LastError: "connection refused"},
		}}
}

func TestTelemetryGolden(t *testing.T) {
	hb := sampleHeartbeat()
	hb.Telemetry = sampleTelemetryReport()
	checkGolden(t, "heartbeat_telemetry.json", SchemaHeartbeat, hb, func() any { return &Heartbeat{} })
	// Read-only documents have no Validate; pin the encoding only.
	checkGolden(t, "node_telemetry.json", SchemaNodeTelemetry, sampleNodeTelemetry(), func() any { return &NodeTelemetry{} })
	checkGolden(t, "link_health_page.json", SchemaLinkHealthPage, sampleLinkPage(), func() any { return &LinkHealthPage{} })
}

func TestTelemetryValidation(t *testing.T) {
	hb := sampleHeartbeat()
	hb.Telemetry = sampleTelemetryReport()
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	// Older agents omit telemetry.
	hb.Telemetry = nil
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *TelemetryReport){
		"peer id":   func(r *TelemetryReport) { r.Links[0].PeerID = "node_bad" },
		"duplicate": func(r *TelemetryReport) { r.Links = append(r.Links, r.Links[0]) },
		"failures":  func(r *TelemetryReport) { r.Links[0].Failures = r.Links[0].Requests + 1 },
		"answered":  func(r *TelemetryReport) { r.Links[0].Answered = r.Links[0].Requests + 1 },
		"error":     func(r *TelemetryReport) { r.Links[0].LastError = "a\x00b" },
		"long":      func(r *TelemetryReport) { r.Links[0].LastError = strings.Repeat("x", 600) },
		"disk":      func(r *TelemetryReport) { r.Disk.FreeBytes = r.Disk.TotalBytes + 1 },
		"too many": func(r *TelemetryReport) {
			for range MaxTelemetryLinks {
				r.Links = append(r.Links, LinkCounters{PeerID: NewID(PrefixNode)})
			}
		},
	} {
		hb := sampleHeartbeat()
		hb.Telemetry = sampleTelemetryReport()
		mut(hb.Telemetry)
		if err := hb.Validate(); CodeOf(err) != CodeInvalidArgument || !strings.HasPrefix((err.(*Error)).Field, "telemetry") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for r, d := range map[TelemetryRange]time.Duration{Range1h: time.Hour, Range6h: 6 * time.Hour, Range24h: 24 * time.Hour, "2d": 0} {
		if r.Duration() != d {
			t.Errorf("%s = %s", r, r.Duration())
		}
	}
	if LinkState("flapping").Valid() || !LinkIdle.Valid() {
		t.Error("link state validity")
	}
}

// The largest valid heartbeat (every report list at its bound, longest
// texts) fits MaxHeartbeatBytes, so telemetry never gets a node's
// heartbeats refused.
func TestMaxHeartbeatFits(t *testing.T) {
	hb := sampleHeartbeat()
	hb.Telemetry = sampleTelemetryReport()
	hb.Telemetry.Links = nil
	for range MaxTelemetryLinks {
		hb.Telemetry.Links = append(hb.Telemetry.Links, LinkCounters{PeerID: NewID(PrefixNode), Requests: 1 << 62, Failures: 1 << 62,
			Answered: 1 << 62, Bytes: 1 << 62, LatencyMicros: 1 << 62, LastError: strings.Repeat("x", maxMessageLen)})
	}
	for range MaxUsageReports {
		hb.Usage = append(hb.Usage, ServiceUsage{ServiceID: NewID(PrefixService), Requests: 1 << 62, Bytes: 1 << 62})
	}
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(hb)
	if len(b) > MaxHeartbeatBytes/2 {
		t.Fatalf("max heartbeat %d bytes, limit %d leaves too little room for share reports", len(b), MaxHeartbeatBytes)
	}
}
