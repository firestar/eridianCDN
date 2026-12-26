package v1

import (
	"slices"
	"strings"
)

// OVHcloud Public Cloud (card B5, v49). The adapter is internal/cloud/ovh,
// wired in internal/roles/controller/cloud_ovh.go. OpenStack Nova returns
// the server's console log (os-getConsoleOutput), so OVH pins host keys
// from the console like AWS and GCP.
const ovhBuilt = true

func init() {
	registerCloudProvider(CloudProviderSpec{ID: CloudOVH, Label: "OVHcloud", Region: "region", Regions: "regions",
		CredentialKind: CredentialKindOVH, NewSecret: func() CloudSecret { return &CloudOVHSecret{} },
		Built: ovhBuilt, order: 80,
		Caps: CloudProviderCaps{HostKey: HostKeyConsole, IncludedDisk: true, IncludedTraffic: true, Currency: "EUR",
			FirewallKind: CloudFirewallSecurityGroup, FirewallLifetime: FirewallKept},
		FixedAddressHint: "an Additional IP or Floating IP routed to the instance"})
}

// OVHcloud subsidiaries (card B5): the public price catalog
// (/v1/order/catalog/public/cloud?ovhSubsidiary=<id>) depends on the
// account's subsidiary (currency, prices) and each subsidiary is served by
// the API of its area only. The lists are the nichandle.OvhSubsidiaryEnum
// of each area's API schema (/1.0/order.json, read 2026-12-24); the
// Europe API refuses a Canada subsidiary ("invalid ovhSubsidiary").
type OVHSubsidiary struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// PriceHost is the API host serving its catalog.
	PriceHost string `json:"price_host"`
	// US: only for OVHcloud US accounts (auth.cloud.ovh.us).
	US bool `json:"us,omitempty"`
}

// OVH API hosts by area.
const (
	OVHAPIEurope = "eu.api.ovh.com"
	OVHAPICanada = "ca.api.ovh.com"
	OVHAPIUS     = "api.us.ovhcloud.com"
)

// OVHSubsidiaries lists the subsidiaries the credential option accepts
// (console: a <select>; small, fixed set).
var OVHSubsidiaries = []OVHSubsidiary{
	{"CZ", "Czech Republic", OVHAPIEurope, false}, {"DE", "Germany", OVHAPIEurope, false}, {"ES", "Spain", OVHAPIEurope, false},
	{"EU", "Europe (other)", OVHAPIEurope, false}, {"FI", "Finland", OVHAPIEurope, false}, {"FR", "France", OVHAPIEurope, false},
	{"GB", "United Kingdom", OVHAPIEurope, false}, {"IE", "Ireland", OVHAPIEurope, false}, {"IT", "Italy", OVHAPIEurope, false},
	{"LT", "Lithuania", OVHAPIEurope, false}, {"MA", "Morocco", OVHAPIEurope, false}, {"NL", "Netherlands", OVHAPIEurope, false},
	{"PL", "Poland", OVHAPIEurope, false}, {"PT", "Portugal", OVHAPIEurope, false}, {"SN", "Senegal", OVHAPIEurope, false},
	{"TN", "Tunisia", OVHAPIEurope, false},
	{"ASIA", "Asia", OVHAPICanada, false}, {"AU", "Australia", OVHAPICanada, false}, {"CA", "Canada (English)", OVHAPICanada, false},
	{"IN", "India", OVHAPICanada, false}, {"QC", "Canada (Quebec)", OVHAPICanada, false}, {"SG", "Singapore", OVHAPICanada, false},
	{"WE", "World (English)", OVHAPICanada, false}, {"WS", "World (Spanish)", OVHAPICanada, false},
	{"US", "United States (OVHcloud US)", OVHAPIUS, true},
}

// OVHSubsidiaryOf returns the subsidiary with id (upper case).
func OVHSubsidiaryOf(id string) (OVHSubsidiary, bool) {
	i := slices.IndexFunc(OVHSubsidiaries, func(s OVHSubsidiary) bool { return s.ID == id })
	if i < 0 {
		return OVHSubsidiary{}, false
	}
	return OVHSubsidiaries[i], true
}

// SubsidiaryOrDefault returns the credential's subsidiary: the one set, else US for
// an OVHcloud US user (the only one there); false when none is known
// (prices are then unavailable, never guessed).
func (o *CloudOVHSecret) SubsidiaryOrDefault() (OVHSubsidiary, bool) {
	if o.Subsidiary != "" {
		return OVHSubsidiaryOf(o.Subsidiary)
	}
	if o.AuthEndpoint() == "https://auth.cloud.ovh.us/v3" {
		return OVHSubsidiaryOf("US")
	}
	return OVHSubsidiary{}, false
}

// validateSubsidiary checks the optional subsidiary against the auth URL's
// area (normalised to upper case).
func (o *CloudOVHSecret) validateSubsidiary() error {
	o.Subsidiary = strings.ToUpper(strings.TrimSpace(o.Subsidiary))
	if o.Subsidiary == "" {
		return nil
	}
	s, ok := OVHSubsidiaryOf(o.Subsidiary)
	us := o.AuthEndpoint() == "https://auth.cloud.ovh.us/v3"
	switch {
	case !ok:
		return secretField("subsidiary", "must be one of the OVHcloud subsidiaries (FR, DE, GB, IE, CA, US …)")
	case s.US != us:
		return secretField("subsidiary", "does not match the auth URL: OVHcloud US users (auth.cloud.ovh.us) use US, all others a non-US subsidiary")
	}
	return nil
}
