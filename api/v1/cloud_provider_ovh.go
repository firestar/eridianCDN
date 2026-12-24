package v1

// OVHcloud Public Cloud (card B5, v49). Owned by B5: flip Built once the
// adapter (internal/cloud/ovh) is finished and wired in
// internal/roles/controller/cloud_ovh.go. OpenStack Nova returns the
// server's console log (os-getConsoleOutput), so OVH pins host keys from
// the console like AWS and GCP; B5 falls back to generated (and changes
// HostKey here) only if the console log proves unreadable.
const ovhBuilt = false

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudOVH, Label: "OVHcloud", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindOVH, NewSecret: func() CloudSecret { return &CloudOVHSecret{} },
		Built: ovhBuilt, order: 80,
		Caps: CloudProviderCaps{HostKey: HostKeyConsole, IncludedDisk: true, IncludedTraffic: true, Currency: "EUR",
			FirewallKind: CloudFirewallSecurityGroup, FirewallLifetime: FirewallKept},
		FixedAddressHint: "an Additional IP or Floating IP routed to the instance"})
}
