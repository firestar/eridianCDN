package auth

import (
	"context"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// last_active follows authenticated requests, written at most once a
// minute per session.
func TestLastActiveThrottled(t *testing.T) {
	ctx := context.Background()
	s, _, clk := newTest(t, Options{})
	sess, cookie := setupOwner(t, s)
	lastActive := func() *time.Time {
		t.Helper()
		u, _, err := s.GetUser(ctx, sess.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		if u.LastActive != nil {
			t.Fatal("stored user document carries last_active")
		}
		return s.withLastActive(ctx, []apiv1.User{u})[0].LastActive
	}
	start := clk.Now()
	if la := lastActive(); la == nil || !la.Equal(start) {
		t.Fatalf("after sign-in last_active = %v, want %v", la, start)
	}
	// Requests within a minute do not write.
	clk.Advance(30 * time.Second)
	if _, err := s.Authenticate(ctx, cookie); err != nil {
		t.Fatal(err)
	}
	if la := lastActive(); !la.Equal(start) {
		t.Fatalf("throttle: last_active moved to %v within a minute", la)
	}
	// A request a minute after the last write records it.
	clk.Advance(40 * time.Second)
	if _, err := s.Authenticate(ctx, cookie); err != nil {
		t.Fatal(err)
	}
	if la := lastActive(); !la.Equal(clk.Now()) {
		t.Fatalf("last_active = %v, want %v", la, clk.Now())
	}
	// A user without sessions or credentials has none.
	if got := s.withLastActive(ctx, []apiv1.User{{ID: apiv1.NewID(apiv1.PrefixUser)}}); got[0].LastActive != nil {
		t.Fatalf("inactive user last_active = %v", got[0].LastActive)
	}
}
