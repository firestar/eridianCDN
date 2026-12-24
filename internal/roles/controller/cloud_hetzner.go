package controller

// Hetzner Cloud adapter wiring (card B1 owns this file). When the adapter
// is finished, B1 adds:
//
//	func init() {
//		registerCloudAdapter(apiv1.CloudHetzner, func(log *slog.Logger) cloud.Provider {
//			return hetzner.New(hetzner.Options{Logger: log})
//		})
//	}
//
// and sets hetznerBuilt = true in api/v1/cloud_provider_hetzner.go.
