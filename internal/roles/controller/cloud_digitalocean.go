package controller

// DigitalOcean adapter wiring (card B2 owns this file). When the adapter
// is finished, B2 adds:
//
//	func init() {
//		registerCloudAdapter(apiv1.CloudDigitalOcean, func(log *slog.Logger) cloud.Provider {
//			return digitalocean.New(digitalocean.Options{Logger: log})
//		})
//	}
//
// and sets digitaloceanBuilt = true in api/v1/cloud_provider_digitalocean.go.
