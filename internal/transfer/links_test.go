package transfer

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// The receiver reports what it observed pulling from its peer: the
// directional link a -> b, with bytes, answered requests and latency.
func TestReplicatorTelemetryLinks(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()
	sh, _, _ := b.shares.Share(share)
	r := runReplicator(t, b, sh)
	waitContent(t, b, "big.bin", data)
	rc, links := r.Telemetry()
	if rc.Files != 1 || rc.Bytes != uint64(len(data)) {
		t.Fatalf("replication counters %+v", rc)
	}
	if len(links) != 1 {
		t.Fatalf("links %+v", links)
	}
	l := links[0]
	if l.PeerID != a.id || l.Requests == 0 || l.Answered != l.Requests || l.Failures != 0 || l.Bytes != uint64(len(data)) || l.LatencyMicros == 0 {
		t.Fatalf("link %+v", l)
	}
	rep := apiv1.TelemetryReport{Replication: &rc, Links: links}
	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	// Peers that leave the share are forgotten.
	r.links.forget(map[string]bool{})
	if _, links := r.Telemetry(); len(links) != 0 {
		t.Fatalf("forgotten links %+v", links)
	}
}

// Unreachable peers count as failed requests with the error kept;
// interrupted bodies mark answered requests failed.
func TestLinkBookFailures(t *testing.T) {
	_, a, b := pair(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	book := &linkBook{}
	pc := newPeerClient(b.creds, time.Now)
	pc.links = book
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pc.get(ctx, apiv1.SharePeer{NodeID: a.id, Address: dead}, "shr_x", "inventory", nil); err == nil {
		t.Fatal("dead peer answered")
	}
	l := book.report()[0]
	if l.Requests != 1 || l.Failures != 1 || l.Answered != 0 || l.LastError == "" {
		t.Fatalf("unreachable %+v", l)
	}
	book.answered(a.id, 2*time.Millisecond, false, "")
	book.interrupted(a.id, errors.New("connection reset\nby peer"))
	l = book.report()[0]
	if l.Requests != 2 || l.Failures != 2 || l.Answered != 1 || l.LatencyMicros != 2000 || strings.ContainsAny(l.LastError, "\n") {
		t.Fatalf("after interruption %+v", l)
	}
	if long := cleanLinkError(strings.Repeat("é", 300)); len(long) > 200 || !strings.HasPrefix(long, "é") {
		t.Fatalf("cleaned %d bytes", len(long))
	}
	// Cancelled requests are not the link's fault.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	pc.get(cctx, apiv1.SharePeer{NodeID: a.id, Address: dead}, "shr_x", "inventory", nil)
	if l = book.report()[0]; l.Requests != 2 {
		t.Fatalf("cancelled request counted: %+v", l)
	}
}
