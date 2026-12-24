package controller

import (
	"log/slog"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/digitalocean"
)

// Card B2: DigitalOcean is built, offered and wired to the real adapter.
func TestDigitalOceanWired(t *testing.T) {
	if s, ok := apiv1.CloudProviderSpecOf(apiv1.CloudDigitalOcean); !ok || !s.Built || apiv1.CloudCredentialKind(apiv1.CloudDigitalOcean) != apiv1.CredentialKindDigitalOcean {
		t.Fatalf("spec %+v", s)
	}
	var found cloud.Provider
	for _, p := range budgetCloudAdapters(slog.New(slog.DiscardHandler)) {
		if p.Name() == apiv1.CloudDigitalOcean {
			found = p
		}
	}
	if _, ok := found.(*digitalocean.Provider); !ok {
		t.Fatalf("digitalocean adapter not wired: %T", found)
	}
}
