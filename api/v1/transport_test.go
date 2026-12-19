package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleTransportSettings() *TransportSettings {
	at := t0.Add(time.Hour)
	ts := DefaultTransportSettings()
	ts.Revision, ts.Concurrency, ts.PollIntervalSeconds = 3, 8, 20
	ts.Note, ts.UpdatedAt, ts.UpdatedBy = "faster catch-up after FRA outage", &at, fixedID(PrefixUser, 1)
	return &ts
}

func TestTransportGolden(t *testing.T) {
	checkGolden(t, "transport_settings.json", SchemaTransportSettings, sampleTransportSettings(), func() any { return &TransportSettings{} })
	checkGolden(t, "transport_rollback.json", SchemaTransportRollback,
		&TransportRollback{Schema: SchemaTransportRollback, Revision: 2, Note: "undo r3"}, func() any { return &TransportRollback{} })
	def := DefaultTransportSettings()
	view := &Transport{Schema: SchemaTransport, Current: *sampleTransportSettings(), Defaults: def, History: []TransportSettings{def},
		Counts: TransportCounts{Applied: 1, Offline: 1},
		Nodes: []TransportNode{
			{NodeID: fixedID(PrefixNode, 1), Hostname: "sfo-edge-01", SiteID: fixedID(PrefixSite, 1), Conn: ConnOnline, State: TransportApplied, AppliedRevision: 3, AppliedKnown: true},
			{NodeID: fixedID(PrefixNode, 2), Conn: ConnOffline, State: TransportOffline, AppliedRevision: 2, AppliedKnown: true},
		}}
	checkGolden(t, "transport.json", SchemaTransport, view, func() any { return &Transport{} })
	val := &TransportValidation{Schema: SchemaTransportValidation, Valid: true, Errors: []TransportProblem{},
		Warnings: []TransportProblem{{Field: "idle_timeout_seconds", Message: "below the poll interval"}},
		Changes:  []TransportChange{{Field: "concurrency", From: 4, To: 8}}, BaseRevision: 3, Targets: 12, Offline: 2}
	checkGolden(t, "transport_validation.json", SchemaTransportValidation, val, func() any { return &TransportValidation{} })

	snap := sampleSnapshot()
	snap.Transport = sampleTransportSettings()
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	snap.Transport.Concurrency = 0
	if err := snap.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "transport.concurrency" {
		t.Fatalf("bad snapshot transport: %v", err)
	}
}

func TestTransportProblems(t *testing.T) {
	def := DefaultTransportSettings()
	if errs, warns := def.Problems(); len(errs)+len(warns) != 0 {
		t.Fatalf("defaults: %v %v", errs, warns)
	}
	for name, c := range map[string]struct {
		mut   func(*TransportSettings)
		field string
		err   bool
	}{
		"concurrency low":   {func(s *TransportSettings) { s.Concurrency = 0 }, "concurrency", true},
		"concurrency high":  {func(s *TransportSettings) { s.Concurrency = 65 }, "concurrency", true},
		"poll":              {func(s *TransportSettings) { s.PollIntervalSeconds = 1 }, "poll_interval_seconds", true},
		"handshake":         {func(s *TransportSettings) { s.HandshakeTimeoutSeconds = 121 }, "handshake_timeout_seconds", true},
		"response":          {func(s *TransportSettings) { s.ResponseTimeoutSeconds = 4 }, "response_timeout_seconds", true},
		"idle":              {func(s *TransportSettings) { s.IdleTimeoutSeconds = 4000 }, "idle_timeout_seconds", true},
		"max idle":          {func(s *TransportSettings) { s.MaxIdlePerPeer = 0 }, "max_idle_per_peer", true},
		"note":              {func(s *TransportSettings) { s.Note = strings.Repeat("x", 257) }, "note", true},
		"warn response":     {func(s *TransportSettings) { s.ResponseTimeoutSeconds = 15 }, "response_timeout_seconds", false},
		"warn idle":         {func(s *TransportSettings) { s.IdleTimeoutSeconds = 5 }, "idle_timeout_seconds", false},
		"warn pool":         {func(s *TransportSettings) { s.MaxIdlePerPeer = 20 }, "max_idle_per_peer", false},
		"warn concurrency":  {func(s *TransportSettings) { s.Concurrency, s.MaxIdlePerPeer = 32, 4 }, "concurrency", false},
		"warn slow polling": {func(s *TransportSettings) { s.PollIntervalSeconds, s.IdleTimeoutSeconds = 600, 900 }, "poll_interval_seconds", false},
	} {
		s := DefaultTransportSettings()
		c.mut(&s)
		errs, warns := s.Problems()
		list := warns
		if c.err {
			list = errs
			if err := s.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != c.field {
				t.Errorf("%s: Validate = %v", name, err)
			}
		} else if err := s.Validate(); err != nil {
			t.Errorf("%s: warning only, Validate = %v", name, err)
		}
		if len(list) != 1 || list[0].Field != c.field {
			t.Errorf("%s: errs %v warns %v", name, errs, warns)
		}
	}
	a, b := DefaultTransportSettings(), DefaultTransportSettings()
	b.Concurrency, b.Note, b.Revision = 8, "other", 9
	d := a.Diff(&b)
	if len(d) != 1 || d[0] != (TransportChange{"concurrency", 4, 8}) || a.SameValues(&b) || TransportSummary(d) != "concurrency 4→8" {
		t.Fatalf("diff %v", d)
	}
	b.Concurrency = 4
	if !a.SameValues(&b) || len(a.Diff(&b)) != 0 || TransportSummary(nil) != "no value changes" {
		t.Fatal("same values")
	}
	if err := (&TransportRollback{Schema: SchemaTransportRollback, Note: "a\x00"}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal(err)
	}
}
