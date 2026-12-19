package control

import (
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestReportInterval (card 42b): the node's report interval shortens the
// heartbeat wait but never lengthens it past the controller's heartbeat.
func TestReportInterval(t *testing.T) {
	a := NewAgent(nil, t.TempDir(), "test", nil, nil)
	if got := a.ReportInterval(); got != DefaultHeartbeat {
		t.Fatalf("default %v", got)
	}
	a.mu.Lock()
	a.wait = 25
	a.view = &apiv1.ClusterSnapshot{Agent: &apiv1.AgentEffective{ReportIntervalSeconds: 10}}
	a.mu.Unlock()
	if got := a.ReportInterval(); got != 10*time.Second {
		t.Fatalf("shortened %v", got)
	}
	a.mu.Lock()
	a.view.Agent.ReportIntervalSeconds = 60
	a.mu.Unlock()
	if got := a.ReportInterval(); got != 25*time.Second {
		t.Fatalf("bounded by the controller %v", got)
	}
	a.mu.Lock()
	a.view.Agent = nil
	a.mu.Unlock()
	if got := a.ReportInterval(); got != 25*time.Second {
		t.Fatalf("cleared %v", got)
	}
}
