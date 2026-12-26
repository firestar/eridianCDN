package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/vultr"
)

// Vultr adapter wiring (card B3; the Built flag is in
// api/v1/cloud_provider_vultr.go).
func init() {
	registerCloudAdapter(apiv1.CloudVultr, func(log *slog.Logger) cloud.Provider {
		return vultr.New(vultr.Options{Logger: log})
	})
}
