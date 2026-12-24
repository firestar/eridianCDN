package controller

import (
	"log/slog"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// Contract v49: a budget adapter is wired only when its card registered
// the factory and flipped its Built flag; B0 wires none.
func TestBudgetCloudAdaptersBehindBuiltFlag(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for _, s := range apiv1.CloudProviderSpecs() {
		if s.Built && !s.Test && s.ID != apiv1.CloudAWS && s.ID != apiv1.CloudAzure && s.ID != apiv1.CloudGCP {
			if _, ok := cloudAdapterFactories[s.ID]; !ok {
				t.Errorf("%s is built but registers no adapter (cloud_%s.go)", s.ID, s.ID)
			}
		}
	}
	// The B0 state: no budget adapter built (adapter cards flip their flag).
	for _, p := range []apiv1.CloudProvider{apiv1.CloudHetzner, apiv1.CloudDigitalOcean, apiv1.CloudVultr, apiv1.CloudLinode, apiv1.CloudOVH} {
		defer apiv1.OverrideCloudProviderBuilt(p, false)()
	}
	if got := budgetCloudAdapters(log); len(got) != 0 {
		t.Fatalf("B0 wires no budget adapter, got %d", len(got))
	}
	registerCloudAdapter(apiv1.CloudVultr, func(*slog.Logger) cloud.Provider {
		p := fake.New("x")
		p.ProviderName = apiv1.CloudVultr
		return p
	})
	defer delete(cloudAdapterFactories, apiv1.CloudVultr)
	if got := budgetCloudAdapters(log); len(got) != 0 {
		t.Fatal("an adapter whose Built flag is off was wired")
	}
	restore := apiv1.OverrideCloudProviderBuilt(apiv1.CloudVultr, true)
	defer restore()
	if got := budgetCloudAdapters(log); len(got) != 1 || got[0].Name() != apiv1.CloudVultr {
		t.Fatalf("built adapter not wired: %v", got)
	}
}
