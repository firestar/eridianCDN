package dnshost

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestAnswers: each assigned nameserver is asked at its public address and
// its answer compared with the saved set (card D6).
func TestAnswers(t *testing.T) {
	f := newFixture(t)
	a := f.server("ns-a", f.sfo, "203.0.113.1", "ns1.example.net", apiv1.FeatureNameserver)
	b := f.server("ns-b", f.ams, "203.0.113.2", "ns2.example.net", apiv1.FeatureNameserver)
	c := f.server("ns-c", f.ams, "203.0.113.3", "ns3.example.net", apiv1.FeatureNameserver)
	d := f.hosted("example.com", a.ID, b.ID, c.ID)
	f.mu.Lock()
	delete(f.reach, c.ID) // its address is gone since
	f.mu.Unlock()
	f.apply(d.ID, upsert("www", apiv1.RecordA, "192.0.2.1"))
	f.dns.servers["203.0.113.1:53"] = provider(map[string]string{"www.example.com/TypeA": "192.0.2.1"})
	f.dns.servers["203.0.113.2:53"] = provider(map[string]string{"www.example.com/TypeA": "192.0.2.9"})
	got, err := f.svc.Answers(f.ctx, d.ID, "www", apiv1.RecordA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Schema != apiv1.SchemaDNSAnswerCheck || got.Name != "www" || !slices.Equal(got.Expected, []string{"192.0.2.1"}) || len(got.Servers) != 3 {
		t.Fatalf("check %+v", got)
	}
	states := map[string]apiv1.DNSAnswerState{}
	for _, s := range got.Servers {
		states[s.Name] = s.State
	}
	if states["ns1.example.net"] != apiv1.AnswerMatch || states["ns2.example.net"] != apiv1.AnswerDifferent || states["ns3.example.net"] != apiv1.AnswerUnreachable {
		t.Errorf("states %v", states)
	}
	// A set that does not exist: absent where nothing is answered.
	got, err = f.svc.Answers(f.ctx, d.ID, "nothing.example.com", apiv1.RecordTXT)
	if err != nil || got.Name != "nothing" || len(got.Expected) != 0 {
		t.Fatalf("absent %+v %v", got, err)
	}
	for _, s := range got.Servers {
		if s.Address != "" && s.State != apiv1.AnswerAbsent {
			t.Errorf("absent set: %+v", s)
		}
	}
	// A server that stops answering is unreachable; one that is not
	// authoritative says so.
	delete(f.dns.servers, "203.0.113.2:53")
	f.dns.servers["203.0.113.1:53"].authoritative = false
	got, _ = f.svc.Answers(f.ctx, d.ID, "www", apiv1.RecordA)
	for _, s := range got.Servers {
		want := map[string]apiv1.DNSAnswerState{"ns1.example.net": apiv1.AnswerNotAuthoritative, "ns2.example.net": apiv1.AnswerUnreachable, "ns3.example.net": apiv1.AnswerUnreachable}[s.Name]
		if s.State != want {
			t.Errorf("%s: %s, want %s", s.Name, s.State, want)
		}
	}
	if _, err := f.svc.Answers(f.ctx, d.ID, "www", "PTR"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("unknown type: %v", err)
	}
}

func TestCompareAnswer(t *testing.T) {
	for _, c := range []struct {
		auth, cmp bool
		want, got []string
		state     apiv1.DNSAnswerState
	}{
		{true, true, []string{"a"}, []string{"a"}, apiv1.AnswerMatch},
		{true, true, []string{"a"}, []string{"b"}, apiv1.AnswerDifferent},
		{true, true, []string{"a"}, nil, apiv1.AnswerMissing},
		{true, true, nil, nil, apiv1.AnswerAbsent},
		{true, true, nil, []string{"a"}, apiv1.AnswerDifferent},
		{true, false, []string{"x"}, []string{"a"}, apiv1.AnswerAnswered},
		{false, true, []string{"a"}, []string{"a"}, apiv1.AnswerNotAuthoritative},
	} {
		if got := compareAnswer(c.auth, c.cmp, c.want, c.got); got != c.state {
			t.Errorf("%+v: %s", c, got)
		}
	}
}
