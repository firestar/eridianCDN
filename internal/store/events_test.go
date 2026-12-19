package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func TestRedact(t *testing.T) {
	in := `{
		"host": "edge-1",
		"Password": "hunter2",
		"ssh": {"private_key": "abc", "user": "deploy", "port": 22},
		"headers": [{"Authorization": "x"}, "Bearer eyJhbGciOi", "plain"],
		"cert": "-----BEGIN RSA PRIVATE KEY-----\nMIIE...",
		"api-key": 12345,
		"aws": {"AccessKeyId": "AKIA...", "region": "eu-west-1"},
		"session_token": null,
		"pin": "1234",
		"spinner": "ok",
		"big": 12345678901234567890
	}`
	out, changed, err := Redact(json.RawMessage(in))
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	var got map[string]any
	dec := json.NewDecoder(strings.NewReader(string(out)))
	dec.UseNumber()
	if err := dec.Decode(&got); err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, secret := range []string{"hunter2", `"abc"`, "eyJhbGciOi", "MIIE", "12345,", "AKIA", "1234\""} {
		if strings.Contains(s, secret) {
			t.Errorf("secret %q survived: %s", secret, s)
		}
	}
	for _, keep := range []string{`"host":"edge-1"`, `"user":"deploy"`, `"port":22`, `"plain"`, `"region":"eu-west-1"`, `"spinner":"ok"`, `"big":12345678901234567890`, `"session_token":null`} {
		if !strings.Contains(s, keep) {
			t.Errorf("non-secret %s lost: %s", keep, s)
		}
	}

	clean := `{"a": 1, "b": {"c": [true]}}`
	out, changed, err = Redact(json.RawMessage(clean))
	if err != nil || changed || string(out) != `{"a":1,"b":{"c":[true]}}` {
		t.Fatalf("clean: %s %v %v", out, changed, err)
	}
	for _, bad := range []string{`[1]`, `"s"`, `{`, `{} {}`, `null`} {
		if _, _, err := Redact(json.RawMessage(bad)); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("Redact(%s): %v", bad, err)
		}
	}
	if out, changed, err := Redact(nil); out != nil || changed || err != nil {
		t.Fatal("empty data")
	}
}

func nodeEvent(typ string) apiv1.Event {
	return apiv1.Event{
		Type:    typ,
		Source:  apiv1.Source{Role: apiv1.RoleAgent, NodeID: nodeActor.ID},
		Actor:   nodeActor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: nodeActor.ID},
	}
}

func TestAppendRedactsDedupesAndResumes(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{})

	ev := nodeEvent("node.credentials.rotated")
	ev.ID = apiv1.NewID(apiv1.PrefixEvent)
	ev.Data = json.RawMessage(`{"token":"s3cr3t","reason":"expiry"}`)
	first, err := s.Append(ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq == 0 || !first.Redacted || strings.Contains(string(first.Data), "s3cr3t") {
		t.Fatalf("append: %+v data=%s", first, first.Data)
	}
	// Redelivery of the same event ID is a no-op returning the stored copy.
	again, err := s.Append(ctx, ev)
	if err != nil || again.Seq != first.Seq {
		t.Fatalf("dedupe: seq %d vs %d, %v", again.Seq, first.Seq, err)
	}
	// Stored data is redacted, not just the returned copy.
	stored, _ := s.Events(ctx, EventQuery{})
	if len(stored) != 1 || strings.Contains(string(stored[0].Data), "s3cr3t") || !stored[0].Redacted {
		t.Fatalf("stored %+v", stored)
	}
	if err := stored[0].Validate(); err != nil {
		t.Fatal(err)
	}

	// Invalid events are rejected.
	bad := nodeEvent("Node Enrolled")
	if _, err := s.Append(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad type: %v", err)
	}
	bad = nodeEvent("node.enrolled")
	bad.Data = json.RawMessage(`[]`)
	if _, err := s.Append(ctx, bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad data: %v", err)
	}

	for _, typ := range []string{"node.enrolled", "job.queued", "node.approved", "share.created"} {
		if _, err := s.Append(ctx, nodeEvent(typ)); err != nil {
			t.Fatal(err)
		}
	}
	page, _ := s.Events(ctx, EventQuery{After: first.Seq, Limit: 2})
	if len(page) != 2 || page[0].Type != "node.enrolled" || page[1].Type != "job.queued" {
		t.Fatalf("page %+v", page)
	}
	rest, _ := s.Events(ctx, EventQuery{After: page[1].Seq})
	if len(rest) != 2 {
		t.Fatalf("resume got %d", len(rest))
	}
	nodes, _ := s.Events(ctx, EventQuery{Type: "node."})
	if len(nodes) != 3 {
		t.Fatalf("prefix filter got %d", len(nodes))
	}
	exact, _ := s.Events(ctx, EventQuery{Type: "node.approved"})
	if len(exact) != 1 {
		t.Fatalf("exact filter got %d", len(exact))
	}
	last := rest[len(rest)-1].Seq

	// Restart: sequence continues, never reused.
	s.Close()
	s = openT(t, path, Options{})
	e, err := s.Append(ctx, nodeEvent("node.enrolled"))
	if err != nil || e.Seq != last+1 {
		t.Fatalf("seq after restart %d, want %d (%v)", e.Seq, last+1, err)
	}
}

func TestPruneKeepsSequenceMonotonic(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	path := dbPath(t)
	s := openT(t, path, Options{Now: clk.Now})
	for range 3 {
		if _, err := s.Append(ctx, nodeEvent("node.enrolled")); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(48 * time.Hour)
	keep, _ := s.Append(ctx, nodeEvent("node.approved"))
	n, err := s.PruneEvents(ctx, clk.Now().Add(-24*time.Hour))
	if err != nil || n != 3 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	// Delete the newest event too: the counter must still not go back.
	if _, err := s.PruneEvents(ctx, clk.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openT(t, path, Options{Now: clk.Now})
	var last uint64
	s.View(ctx, func(r *ReadTx) (err error) {
		last, err = r.LastSeq()
		return err
	})
	if last != keep.Seq {
		t.Fatalf("LastSeq %d, want %d", last, keep.Seq)
	}
	e, _ := s.Append(ctx, nodeEvent("node.enrolled"))
	if e.Seq != keep.Seq+1 {
		t.Fatalf("seq %d reused after prune, want %d", e.Seq, keep.Seq+1)
	}
}

func TestResourceEventDataRedacted(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceUser, "usr_a", []byte(`{"email":"a@example.test"}`), Change{
			Actor:     userActor,
			Summary:   "invite accepted",
			EventData: json.RawMessage(`{"password":"pw","email":"a@example.test"}`),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Events(ctx, EventQuery{Type: "user.created"})
	if len(evs) != 1 {
		t.Fatalf("%d events", len(evs))
	}
	d := string(evs[0].Data)
	if strings.Contains(d, `"pw"`) || !strings.Contains(d, `"summary":"invite accepted"`) || !evs[0].Redacted {
		t.Fatalf("event data %s redacted=%v", d, evs[0].Redacted)
	}
}
