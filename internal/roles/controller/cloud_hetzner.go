package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/hetzner"
)

// Hetzner Cloud adapter wiring (card B1, contract v49). Built is set in
// api/v1/cloud_provider_hetzner.go.
func init() {
	registerCloudAdapter(apiv1.CloudHetzner, func(log *slog.Logger) cloud.Provider {
		return hetzner.New(hetzner.Options{Logger: log})
	})
}
