package hetzner

import (
	"context"
	"testing"
)

// Card B7: a create whose answer is lost (the server exists) returns that
// server in the same call instead of failing the attempt; one server only.
func TestCreateLostAnswerFindsServer(t *testing.T) {
	m := newMock(t)
	p := m.provider()
	m.set(func(m *mockHZ) { m.Lose["servers.create"] = 1 })
	inst, err := p.Create(context.Background(), goodCred, createReq(t, "cprv_lost-1"))
	if err != nil || inst.ID == "" {
		t.Fatalf("create after a lost answer: %+v %v", inst, err)
	}
	if n := len(m.Live()); n != 1 || m.Count("servers.create") != 1 {
		t.Fatalf("servers %d, creates %d", n, m.Count("servers.create"))
	}
}
