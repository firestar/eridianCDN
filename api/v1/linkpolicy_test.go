package v1

import (
	"testing"
)

func sampleLinkPolicy() *LinkPolicy {
	return &LinkPolicy{Schema: SchemaLinkPolicy, ID: fixedID(PrefixLinkPolicy, 1), Revision: 2,
		LinkPolicySpec: LinkPolicySpec{FromNodeID: fixedID(PrefixNode, 1), ToNodeID: fixedID(PrefixNode, 2), Enabled: true,
			ForwardBytesPerSecond: 50 << 20, ReverseBytesPerSecond: 0, SlowMs: 250, MaxAttempts: 5, Note: "transatlantic"},
		CreatedAt: t0, UpdatedAt: t0, UpdatedBy: fixedID(PrefixUser, 1)}
}

func TestLinkPolicyGolden(t *testing.T) {
	req := &LinkPolicyRequest{Schema: SchemaLinkPolicyRequest, LinkPolicySpec: sampleLinkPolicy().LinkPolicySpec}
	page := &LinkPolicyPage{Schema: SchemaLinkPolicyPage, Items: []LinkPolicy{*sampleLinkPolicy()}, NextCursor: fixedID(PrefixLinkPolicy, 1)}
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"link_policy.json", SchemaLinkPolicy, sampleLinkPolicy(), func() any { return &LinkPolicy{} }},
		{"link_policy_request.json", SchemaLinkPolicyRequest, req, func() any { return &LinkPolicyRequest{} }},
		{"link_policy_page.json", SchemaLinkPolicyPage, page, func() any { return &LinkPolicyPage{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestLinkPolicyValidation(t *testing.T) {
	if err := sampleLinkPolicy().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(p *LinkPolicy){
		"from_node_id":             func(p *LinkPolicy) { p.FromNodeID = "node_bad" },
		"to_node_id":               func(p *LinkPolicy) { p.ToNodeID = p.FromNodeID },
		"forward_bytes_per_second": func(p *LinkPolicy) { p.ForwardBytesPerSecond = MaxLinkBytesPerSecond + 1 },
		"reverse_bytes_per_second": func(p *LinkPolicy) { p.ReverseBytesPerSecond = MaxLinkBytesPerSecond + 1 },
		"slow_ms":                  func(p *LinkPolicy) { p.SlowMs = MaxLinkSlowMs + 1 },
		"max_attempts":             func(p *LinkPolicy) { p.MaxAttempts = MaxLinkAttempts + 1 },
		"note":                     func(p *LinkPolicy) { p.Note = "bad\nnote" },
		"id":                       func(p *LinkPolicy) { p.ID = fixedID(PrefixNode, 9) },
	}
	for field, mut := range bad {
		p := sampleLinkPolicy()
		mut(p)
		err := p.Validate()
		if CodeOf(err) != CodeInvalidArgument {
			t.Fatalf("%s: got %v", field, err)
		}
		if e := err.(*Error); e.Field != field {
			t.Fatalf("%s: field %q", field, e.Field)
		}
	}
	neg := sampleLinkPolicy()
	neg.MaxAttempts = -1
	if neg.Validate() == nil {
		t.Fatal("negative attempts accepted")
	}
}

func TestLinkPolicyFor(t *testing.T) {
	p := sampleLinkPolicy()
	a, b := p.FromNodeID, p.ToNodeID
	// b receives the forward direction (a -> b).
	nb := p.For(b)
	if nb.PeerID != a || nb.ReceiveBytesPerSecond != 50<<20 || nb.SendBytesPerSecond != 0 || nb.Attempts() != 5 {
		t.Fatalf("to side: %+v", nb)
	}
	na := p.For(a)
	if na.PeerID != b || na.ReceiveBytesPerSecond != 0 || na.SendBytesPerSecond != 50<<20 {
		t.Fatalf("from side: %+v", na)
	}
	if p.For(fixedID(PrefixNode, 3)) != nil {
		t.Fatal("unrelated node got the policy")
	}
	if !p.Joins(b, a) || p.Joins(a, fixedID(PrefixNode, 3)) {
		t.Fatal("Joins")
	}
	if (&NodeLinkPolicy{}).Attempts() != DefaultLinkAttempts {
		t.Fatal("default attempts")
	}
}

func TestSnapshotLinkPolicies(t *testing.T) {
	self := fixedID(PrefixNode, 2)
	ok := []NodeLinkPolicy{*sampleLinkPolicy().For(self)}
	if err := validateNodeLinkPolicies(ok, self); err != nil {
		t.Fatal(err)
	}
	for name, ps := range map[string][]NodeLinkPolicy{
		"self":     {{PolicyID: fixedID(PrefixLinkPolicy, 1), PeerID: self}},
		"repeated": {ok[0], ok[0]},
		"attempts": {{PolicyID: ok[0].PolicyID, PeerID: ok[0].PeerID, MaxAttempts: 99}},
		"policy":   {{PolicyID: "lnk_x", PeerID: ok[0].PeerID}},
	} {
		if validateNodeLinkPolicies(ps, self) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
