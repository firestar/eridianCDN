package controller

import (
	"log/slog"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// Contract v49: a budget adapter is wired only when its card registered
// the factory and flipped its Built flag. (B0 wired none; each adapter
// card B1-B5 adds one, so the counts follow the registry.)
func TestBudgetCloudAdaptersBehindBuiltFlag(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	built := 0
	var unbuilt apiv1.CloudProvider
	for _, s := range apiv1.CloudProviderSpecs() {
		if s.Test || s.ID == apiv1.CloudAWS || s.ID == apiv1.CloudAzure || s.ID == apiv1.CloudGCP {
			continue
		}
		_, registered := cloudAdapterFactories[s.ID]
		switch {
		case s.Built && !registered:
			t.Errorf("%s is built but registers no adapter (cloud_%s.go)", s.ID, s.ID)
		case s.Built:
			built++
		case !registered && unbuilt == "":
			unbuilt = s.ID
		}
	}
	if got := budgetCloudAdapters(log); len(got) != built {
		t.Fatalf("wired %d budget adapters, %d are built", len(got), built)
	}
	if unbuilt == "" {
		t.Skip("every budget provider is built: nothing left to check the flag with")
	}
	registerCloudAdapter(unbuilt, func(*slog.Logger) cloud.Provider {
		p := fake.New("x")
		p.ProviderName = unbuilt
		return p
	})
	defer delete(cloudAdapterFactories, unbuilt)
	if got := budgetCloudAdapters(log); len(got) != built {
		t.Fatal("an adapter whose Built flag is off was wired")
	}
	restore := apiv1.OverrideCloudProviderBuilt(unbuilt, true)
	defer restore()
	got := budgetCloudAdapters(log)
	found := false
	for _, p := range got {
		found = found || p.Name() == unbuilt
	}
	if len(got) != built+1 || !found {
		t.Fatalf("built adapter %s not wired: %v", unbuilt, got)
	}
}
