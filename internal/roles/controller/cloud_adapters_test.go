package controller

import (
	"log/slog"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// Contract v49: a budget adapter is wired only when its card registered
// the factory and flipped its Built flag (B0 wired none; B1 onwards one
// per finished adapter).
func TestBudgetCloudAdaptersBehindBuiltFlag(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var built []apiv1.CloudProvider
	for _, s := range apiv1.CloudProviderSpecs() {
		if s.Built && !s.Test && s.ID != apiv1.CloudAWS && s.ID != apiv1.CloudAzure && s.ID != apiv1.CloudGCP {
			built = append(built, s.ID)
			if _, ok := cloudAdapterFactories[s.ID]; !ok {
				t.Errorf("%s is built but registers no adapter (cloud_%s.go)", s.ID, s.ID)
			}
		}
	}
	names := func() []apiv1.CloudProvider {
		var out []apiv1.CloudProvider
		for _, p := range budgetCloudAdapters(log) {
			out = append(out, p.Name())
		}
		return out
	}
	if got := names(); !slices.Equal(got, built) {
		t.Fatalf("wired %v, want the built budget adapters %v", got, built)
	}
	// An unbuilt provider with a registered factory is not wired until
	// its flag flips.
	var probe apiv1.CloudProvider
	for _, p := range []apiv1.CloudProvider{apiv1.CloudVultr, apiv1.CloudDigitalOcean, apiv1.CloudLinode, apiv1.CloudOVH} {
		if _, ok := cloudAdapterFactories[p]; !ok && !slices.Contains(built, p) {
			probe = p
			break
		}
	}
	if probe == "" {
		return // every budget adapter is built
	}
	registerCloudAdapter(probe, func(*slog.Logger) cloud.Provider {
		p := fake.New("x")
		p.ProviderName = probe
		return p
	})
	defer delete(cloudAdapterFactories, probe)
	if got := names(); slices.Contains(got, probe) {
		t.Fatal("an adapter whose Built flag is off was wired")
	}
	restore := apiv1.OverrideCloudProviderBuilt(probe, true)
	defer restore()
	if got := names(); !slices.Contains(got, probe) || len(got) != len(built)+1 {
		t.Fatalf("built adapter not wired: %v", got)
	}
}
