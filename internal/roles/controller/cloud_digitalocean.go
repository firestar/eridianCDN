package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/digitalocean"
)

// DigitalOcean adapter wiring (card B2 owns this file; contract v49).
func init() {
	registerCloudAdapter(apiv1.CloudDigitalOcean, func(log *slog.Logger) cloud.Provider {
		return digitalocean.New(digitalocean.Options{Logger: log})
	})
}
