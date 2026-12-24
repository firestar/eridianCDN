package controller

import (
	"log/slog"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// Contract v49: a budget adapter is wired only when its card registered
// the factory and flipped its Built flag (B1-B5 wire theirs).
func TestBudgetCloudAdaptersBehindBuiltFlag(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	built := 0
	for _, s := range apiv1.CloudProviderSpecs() {
		if s.Built && !s.Test && s.ID != apiv1.CloudAWS && s.ID != apiv1.CloudAzure && s.ID != apiv1.CloudGCP {
			built++
			if _, ok := cloudAdapterFactories[s.ID]; !ok {
				t.Errorf("%s is built but registers no adapter (cloud_%s.go)", s.ID, s.ID)
			}
		}
	}
	if got := budgetCloudAdapters(log); len(got) != built {
		t.Fatalf("%d budget adapters wired, %d built", len(got), built)
	}
	// An unbuilt provider with a factory stays unwired until built.
	var probe apiv1.CloudProvider
	for _, s := range apiv1.CloudProviderSpecs() {
		if _, ok := cloudAdapterFactories[s.ID]; !ok && !s.Built && !s.Test {
			probe = s.ID
			break
		}
	}
	if probe == "" {
		return // every budget provider is built
	}
	registerCloudAdapter(probe, func(*slog.Logger) cloud.Provider {
		p := fake.New("x")
		p.ProviderName = probe
		return p
	})
	defer delete(cloudAdapterFactories, probe)
	if got := budgetCloudAdapters(log); len(got) != built {
		t.Fatal("an adapter whose Built flag is off was wired")
	}
	restore := apiv1.OverrideCloudProviderBuilt(probe, true)
	defer restore()
	got := budgetCloudAdapters(log)
	found := false
	for _, p := range got {
		found = found || p.Name() == probe
	}
	if len(got) != built+1 || !found {
		t.Fatalf("built adapter %s not wired: %v", probe, got)
	}
}
