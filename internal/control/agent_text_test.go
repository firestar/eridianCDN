package control

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// Probe output and apply errors must never make the controller refuse a
// heartbeat (which would leave the node looking offline).
func TestHeartbeatTextIsSanitized(t *testing.T) {
	a := &Agent{Logger: slog.New(slog.DiscardHandler)}
	a.AddProbe(func(context.Context) apiv1.HealthCheck {
		return apiv1.HealthCheck{Name: "disk", Status: apiv1.StatusFailing, Message: "line1\nline2\t" + strings.Repeat("é", 400)}
	})
	a.AddProbe(func(context.Context) apiv1.HealthCheck {
		return apiv1.HealthCheck{Name: "disk", Status: apiv1.StatusOK} // duplicate
	})
	a.AddProbe(func(context.Context) apiv1.HealthCheck {
		return apiv1.HealthCheck{Name: "Bad Name", Status: apiv1.StatusOK}
	})
	status, checks := a.health(context.Background())
	if status != apiv1.StatusFailing || len(checks) != 1 {
		t.Fatalf("status %s, checks %+v", status, checks)
	}
	now := time.Now()
	hb := apiv1.Heartbeat{
		Schema: apiv1.SchemaHeartbeat, NodeID: apiv1.NewID(apiv1.PrefixNode), BootID: "boot1234", Seq: 1,
		StartedAt: now, SentAt: now, Version: "test", Roles: []apiv1.Role{apiv1.RoleAgent},
		ApplyError: cleanText("persist snapshot: " + strings.Repeat("/very/long/path", 100) + "\n"),
		Status:     status, Checks: checks,
	}
	if err := hb.Validate(); err != nil {
		t.Fatalf("sanitized heartbeat rejected: %v", err)
	}
	if len(hb.ApplyError) > 512 || len(checks[0].Message) > 512 {
		t.Fatal("text not truncated")
	}
}
