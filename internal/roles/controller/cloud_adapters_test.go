package controller

import (
	"log/slog"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// Contract v49: a budget adapter is wired only when its card registered
// the factory and flipped its Built flag. Every built budget provider
// registers a factory; switching one flag off unwires exactly that one.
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
	if len(built) == 0 {
		return
	}
	probe := built[0]
	restore := apiv1.OverrideCloudProviderBuilt(probe, false)
	if got := names(); slices.Contains(got, probe) || len(got) != len(built)-1 {
		restore()
		t.Fatalf("an adapter whose Built flag is off was wired: %v", got)
	}
	restore()
	if got := names(); !slices.Equal(got, built) {
		t.Fatalf("flag restored but wiring is %v, want %v", got, built)
	}
}
