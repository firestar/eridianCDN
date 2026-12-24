package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/ovh"
)

// OVHcloud adapter wiring (card B5, contract v49). Built is set in
// api/v1/cloud_provider_ovh.go.
func init() {
	registerCloudAdapter(apiv1.CloudOVH, func(log *slog.Logger) cloud.Provider {
		return ovh.New(ovh.Options{Logger: log})
	})
}
