package controller

// OVHcloud adapter wiring (card B5 owns this file). When the adapter is
// finished, B5 adds:
//
//	func init() {
//		registerCloudAdapter(apiv1.CloudOVH, func(log *slog.Logger) cloud.Provider {
//			return ovh.New(ovh.Options{Logger: log})
//		})
//	}
//
// and sets ovhBuilt = true in api/v1/cloud_provider_ovh.go.
