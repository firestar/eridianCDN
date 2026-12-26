package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Cloud settings (card CS6): the controller-wide high-cost threshold and
// catalog/price cache TTLs, and per-account allow-lists. Both are stored
// on the controller and managed in the console and through MCP; nothing
// is configured only in a file.

func loadCloudSettings(r *store.ReadTx) (apiv1.CloudSettings, error) {
	res, err := r.Get(apiv1.ResourceCloudSettings, apiv1.CloudSettingsID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.DefaultCloudSettings(), nil
	}
	if err != nil {
		return apiv1.CloudSettings{}, err
	}
	var s apiv1.CloudSettings
	if err := json.Unmarshal(res.Data, &s); err != nil {
		return s, apiv1.Wrap(apiv1.CodeInternal, err, "decode cloud settings")
	}
	s.Schema, s.Revision = apiv1.SchemaCloudSettings, res.Revision
	return s, nil
}

// CloudSettings returns the controller-wide cloud settings (defaults at
// revision 0 while never saved).
func (s *Service) CloudSettings(ctx context.Context) (apiv1.CloudSettings, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.CloudSettings{}, err
	}
	var out apiv1.CloudSettings
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = loadCloudSettings(r)
		return err
	})
	return out, err
}

// PutCloudSettings replaces the settings. expected is the revision the
// caller saw (If-Match; may be omitted only while never saved).
func (s *Service) PutCloudSettings(ctx context.Context, actor apiv1.Actor, expected uint64, next apiv1.CloudSettings) (apiv1.CloudSettings, error) {
	if err := next.Validate(); err != nil {
		return apiv1.CloudSettings{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CloudSettings{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadCloudSettings(&tx.ReadTx)
		if err != nil {
			return err
		}
		if cur.Revision > 0 || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceCloudSettings, apiv1.CloudSettingsID, expected, cur.Revision); err != nil {
				return err
			}
		}
		now := tx.Now().UTC().Truncate(time.Second)
		// v49: an absent currency_rates (older clients) keeps the stored
		// rates; {} clears them.
		if next.CurrencyRates == nil {
			next.CurrencyRates = cur.CurrencyRates
		}
		next.Schema, next.UpdatedAt, next.UpdatedBy, next.Revision = apiv1.SchemaCloudSettings, &now, actor.ID, cur.Revision+1
		data, _ := json.Marshal(next)
		ev := map[string]any{"high_cost_threshold_usd_micros": next.HighCostThresholdUSDMicros,
			"catalog_ttl_seconds": next.CatalogTTLSeconds, "price_ttl_seconds": next.PriceTTLSeconds}
		if len(next.CurrencyRates) > 0 || len(cur.CurrencyRates) > 0 {
			ev["currency_rates"] = next.CurrencyRates
		}
		ch := store.Change{Actor: actor, Summary: cloudSettingsSummary(cur, next), EventData: mustJSON(ev)}
		if cur.Revision == 0 {
			_, err = tx.Create(apiv1.ResourceCloudSettings, apiv1.CloudSettingsID, data, ch)
		} else {
			_, err = tx.Update(apiv1.ResourceCloudSettings, apiv1.CloudSettingsID, cur.Revision, data, ch)
		}
		return err
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists {
		err = apiv1.Errorf(apiv1.CodeRevisionMismatch, "cloud settings changed: reload and retry")
	}
	if err != nil {
		return apiv1.CloudSettings{}, err
	}
	return s.CloudSettings(ctx)
}

func cloudSettingsSummary(a, b apiv1.CloudSettings) string {
	var parts []string
	if a.HighCostThresholdUSDMicros != b.HighCostThresholdUSDMicros {
		parts = append(parts, fmt.Sprintf("high-cost threshold $%.2f", float64(b.HighCostThresholdUSDMicros)/1e6))
	}
	if a.CatalogTTLSeconds != b.CatalogTTLSeconds {
		parts = append(parts, fmt.Sprintf("catalog cache %ds", b.CatalogTTLSeconds))
	}
	if !maps.Equal(a.CurrencyRates, b.CurrencyRates) {
		var rates []string
		for _, c := range slices.Sorted(maps.Keys(b.CurrencyRates)) {
			rates = append(rates, c+" "+b.CurrencyRates[c])
		}
		if len(rates) == 0 {
			rates = []string{"none"}
		}
		parts = append(parts, "USD rates "+strings.Join(rates, ", "))
	}
	if a.PriceTTLSeconds != b.PriceTTLSeconds {
		parts = append(parts, fmt.Sprintf("price cache %ds", b.PriceTTLSeconds))
	}
	if len(parts) == 0 {
		return "cloud settings saved"
	}
	return "cloud settings: " + strings.Join(parts, ", ")
}

// normalizeAllow trims, de-duplicates and sorts an allow-list.
func normalizeAllow(list []string) []string {
	var out []string
	for _, e := range list {
		if e = strings.TrimSpace(e); e != "" && !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	slices.Sort(out)
	return out
}

// PutAccountSettings replaces an account's allow-lists (If-Match
// required). Empty lists remove the limit.
func (s *Service) PutAccountSettings(ctx context.Context, actor apiv1.Actor, id string, expected uint64, next apiv1.CloudAccountSettings) (apiv1.CloudAccount, error) {
	if expected == 0 {
		return apiv1.CloudAccount{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match with the current revision is required").WithField("If-Match")
	}
	next.AllowedRegions, next.AllowedSizes = normalizeAllow(next.AllowedRegions), normalizeAllow(next.AllowedSizes)
	if err := next.Validate(); err != nil {
		return apiv1.CloudAccount{}, err
	}
	next.Schema = apiv1.SchemaCloudAccountSettings
	return s.updateAccount(ctx, actor, id, expected, "cloud account settings saved", func(_ *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error) {
		if next.Empty() {
			a.Settings = nil
		} else {
			cp := next
			a.Settings = &cp
		}
		return []apiv1.Event{controllerEvent("cloud_account.settings_changed", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id},
			map[string]any{"allowed_regions": len(next.AllowedRegions), "allowed_sizes": len(next.AllowedSizes)})}, nil
	})
}
