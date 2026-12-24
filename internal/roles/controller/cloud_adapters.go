package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Budget cloud adapters (contract v49, docs/budget-clouds-contract.md).
// Each adapter card registers its factory in its own file
// cloud_<provider>.go (cards B1-B5) and flips Built in
// api/v1/cloud_provider_<provider>.go; an adapter is wired only when both
// are done, so an unfinished one is never offered.

type cloudAdapterFactory func(log *slog.Logger) cloud.Provider

var cloudAdapterFactories = map[apiv1.CloudProvider]cloudAdapterFactory{}

// registerCloudAdapter adds a budget provider's adapter (init time only).
func registerCloudAdapter(p apiv1.CloudProvider, f cloudAdapterFactory) {
	if _, dup := cloudAdapterFactories[p]; dup {
		panic("cloud adapter registered twice: " + string(p))
	}
	cloudAdapterFactories[p] = f
}

// budgetCloudAdapters returns the adapters of built budget providers in
// registry order.
func budgetCloudAdapters(log *slog.Logger) []cloud.Provider {
	var out []cloud.Provider
	for _, s := range apiv1.CloudProviderSpecs() {
		f, ok := cloudAdapterFactories[s.ID]
		if !ok || !s.Built || s.Test {
			continue
		}
		out = append(out, f(log.With("component", "cloud."+string(s.ID))))
	}
	return out
}
