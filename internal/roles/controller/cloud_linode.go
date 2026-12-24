package controller

// Akamai Linode adapter wiring (card B4 owns this file). When the adapter
// is finished, B4 adds:
//
//	func init() {
//		registerCloudAdapter(apiv1.CloudLinode, func(log *slog.Logger) cloud.Provider {
//			return linode.New(linode.Options{Logger: log})
//		})
//	}
//
// and sets linodeBuilt = true in api/v1/cloud_provider_linode.go.
