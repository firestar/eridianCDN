package controller

import (
	"log/slog"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/linode"
)

// Akamai Linode adapter wiring (card B4).
func init() {
	registerCloudAdapter(apiv1.CloudLinode, func(log *slog.Logger) cloud.Provider {
		return linode.New(linode.Options{Logger: log})
	})
}
