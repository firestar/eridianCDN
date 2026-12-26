package cloud

import (
	"fmt"

	apiv1 "eridian/api/v1"
)

// Currencies (contract v49). Providers that bill in another currency than
// USD report native prices; the controller converts them at the rate the
// operator set in the cloud settings (currency_rates, console Settings >
// Cloud provisioning, MCP eridian_cloud_settings). Limits, the high-cost
// check and the cost confirmation stay in USD. There is no outside rate
// service: without a rate a provider's prices show natively and nothing
// can be provisioned through it.

func rateMissingMessage(currency string) string {
	return fmt.Sprintf("prices are in %s and the controller has no USD rate for %s: set one under Settings > Cloud provisioning > "+
		"Currency rates (%s, for example \"%s\": \"1.08\") before provisioning", currency, currency, apiv1.CurrencyRateSetting, currency)
}

// rateMissingError refuses creation without a rate (failed_precondition,
// reason currency_rate_missing).
func rateMissingError(currency string) error {
	return precondition("currency_rate_missing", "%s", rateMissingMessage(currency)).WithField("currency_rates").
		WithDetail("currency", currency).WithDetail("setting", "currency_rates")
}
