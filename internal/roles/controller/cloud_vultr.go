package controller

// Vultr adapter wiring (card B3 owns this file). When the adapter is
// finished, B3 adds:
//
//	func init() {
//		registerCloudAdapter(apiv1.CloudVultr, func(log *slog.Logger) cloud.Provider {
//			return vultr.New(vultr.Options{Logger: log})
//		})
//	}
//
// and sets vultrBuilt = true in api/v1/cloud_provider_vultr.go.
