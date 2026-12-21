package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Legacy allow-lists (ST2 gap): credentials used to carry size and region
// allow-lists (AWS instance_types/regions, Azure vm_sizes/locations, GCP
// machine_types/zones). They are non-secret settings: size lists move once
// into the account's allowed_sizes, and the engine strips both lists
// before calling an adapter, so an account sees every region its provider
// offers unless its allowed_regions setting limits it (1.1.1). Older
// controllers also copied the region list into allowed_regions;
// ReleaseLegacyRegions clears such an unchanged copy once.

// legacyKeys are the credential keys of a provider's region and size lists.
func legacyKeys(p apiv1.CloudProvider) (regions, sizes string) {
	switch p {
	case apiv1.CloudAWS:
		return "regions", "instance_types"
	case apiv1.CloudAzure:
		return "locations", "vm_sizes"
	case apiv1.CloudGCP:
		return "zones", "machine_types"
	}
	return "", ""
}

// legacyAllowLists returns the region and size lists of credential data
// (nil for providers without them or data that is not a JSON object).
func legacyAllowLists(p apiv1.CloudProvider, data []byte) (regions, sizes []string) {
	rk, sk := legacyKeys(p)
	if rk == "" {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return nil, nil
	}
	list := func(k string) []string {
		var l []string
		if raw, ok := m[k]; ok && json.Unmarshal(raw, &l) == nil {
			return normalizeAllow(l)
		}
		return nil
	}
	return list(rk), list(sk)
}

// withoutLegacyLists returns data without the provider's region and size
// lists, so adapters never read them: every region is offered, and the
// account's allowed_regions/allowed_sizes are the only allow-lists.
func withoutLegacyLists(p apiv1.CloudProvider, data []byte) []byte {
	rk, sk := legacyKeys(p)
	if sk == "" {
		return data
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	_, hasR := m[rk]
	_, hasS := m[sk]
	if !hasR && !hasS {
		return data
	}
	delete(m, rk)
	delete(m, sk)
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}

// withAccountSizes sets the provider's size list in data to the account's
// allowed_sizes when every entry is a size the migrated credential list
// named (names the adapter accepted before), so the v1 catalog (which
// otherwise offers only a default short list) still lists them. Other
// lists are left to the default list plus the AllowsSize filter.
func withAccountSizes(a apiv1.CloudAccount, data []byte) []byte {
	_, sk := legacyKeys(a.Provider)
	if sk == "" || a.Settings == nil || len(a.Settings.AllowedSizes) == 0 || a.LegacyAllowLists == nil {
		return data
	}
	for _, e := range a.Settings.AllowedSizes {
		if !slices.Contains(a.LegacyAllowLists.Sizes, e) {
			return data
		}
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	m[sk] = mustJSON(a.Settings.AllowedSizes)
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}

// migrateLegacy fills a's empty allowed_sizes from the credential's size
// list and records both lists (region lists are recorded, not copied: the
// credential's region list no longer limits anything). It reports whether
// a changed.
func migrateLegacy(a *apiv1.CloudAccount, regions, sizes []string, now func() apiv1.CloudLegacyAllowLists) bool {
	if a.LegacyAllowLists != nil || (len(regions) == 0 && len(sizes) == 0) {
		return false
	}
	rec := now()
	rec.Regions, rec.Sizes = regions, sizes
	next := apiv1.CloudAccountSettings{}
	if a.Settings != nil {
		next = *a.Settings
	}
	move := func(field string, from []string, to *[]string) {
		if len(from) == 0 {
			return
		}
		if len(*to) > 0 {
			rec.Kept = append(rec.Kept, field)
			return
		}
		*to = slices.Clone(from)
		rec.Copied = append(rec.Copied, field)
	}
	move("allowed_sizes", sizes, &next.AllowedSizes)
	if len(next.AllowedSizes) > apiv1.MaxCloudAllowList {
		next.AllowedSizes = next.AllowedSizes[:apiv1.MaxCloudAllowList]
	}
	if next.Validate() != nil {
		// A legacy entry the settings cannot hold (should not happen: the
		// adapters' name rules are stricter): record, copy nothing.
		rec.Kept = append(rec.Kept, rec.Copied...)
		rec.Copied = nil
	} else if !next.Empty() {
		next.Schema = apiv1.SchemaCloudAccountSettings
		a.Settings = &next
	}
	a.LegacyAllowLists = &rec
	return true
}

// MigrateLegacyAllowLists moves credential allow-lists into the account
// settings of every account not migrated yet; accounts whose credential
// holds no list are left alone (checked again next time). Unreadable
// credentials are skipped. Returns the number of accounts changed.
func (s *Service) MigrateLegacyAllowLists(ctx context.Context) (int, error) {
	st, err := s.store()
	if err != nil {
		return 0, err
	}
	var todo []apiv1.CloudAccount
	if err := st.View(ctx, func(r *store.ReadTx) error {
		list, err := listAll(r, apiv1.ResourceCloudAccount)
		if err != nil {
			return err
		}
		for _, res := range list {
			a, err := decodeAccount(res)
			if err != nil {
				return err
			}
			if a.LegacyAllowLists == nil {
				todo = append(todo, a)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	n := 0
	for _, a := range todo {
		if s.migrateAccount(ctx, a) {
			n++
		}
	}
	return n, nil
}

// migrateAccount migrates one account; true when it changed.
func (s *Service) migrateAccount(ctx context.Context, a apiv1.CloudAccount) bool {
	cred, err := s.readRawCredential(a)
	if err != nil {
		return false
	}
	regions, sizes := legacyAllowLists(a.Provider, cred.Data)
	if len(regions) == 0 && len(sizes) == 0 {
		return false
	}
	changed := false
	_, err = s.updateAccount(ctx, systemActor, a.ID, 0, "cloud account allow-lists moved out of the credential",
		func(tx *store.Tx, acc *apiv1.CloudAccount) ([]apiv1.Event, error) {
			if !migrateLegacy(acc, regions, sizes, func() apiv1.CloudLegacyAllowLists {
				return apiv1.CloudLegacyAllowLists{MigratedAt: tx.Now()}
			}) {
				return nil, errNoChange
			}
			changed = true
			rec := acc.LegacyAllowLists
			return []apiv1.Event{controllerEvent("cloud_account.allow_lists_migrated", systemActor,
				apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: acc.ID},
				map[string]any{"credential_ref": acc.CredentialRef, "regions": len(rec.Regions), "sizes": len(rec.Sizes),
					"copied": rec.Copied, "kept": rec.Kept})}, nil
		})
	if err != nil {
		if !errors.Is(err, errNoChange) {
			s.log.Warn("move cloud account allow-lists failed", "account", a.ID, "err", err)
		}
		return false
	}
	if changed {
		s.InvalidateCatalog(a.ID)
		s.log.Info("cloud account allow-lists moved out of the credential", "account", a.ID,
			"regions", strings.Join(regions, ","), "sizes", len(sizes))
	}
	return changed
}

// releaseLegacyRegions reviews once an account whose allowed_regions an
// older controller copied from the credential's region list: when the
// setting still equals that copy it is cleared (the account then sees
// every region), otherwise the user changed it and it is kept. It records
// the review in a's LegacyAllowLists and reports (changed, cleared).
func releaseLegacyRegions(a *apiv1.CloudAccount, now time.Time) (changed, cleared bool) {
	l := a.LegacyAllowLists
	if l == nil || l.RegionsReleasedAt != nil || !slices.Contains(l.Copied, "allowed_regions") {
		return false, false
	}
	if s := a.Settings; s != nil && len(s.AllowedRegions) > 0 {
		copied := l.Regions
		if len(copied) > apiv1.MaxCloudAllowList {
			copied = copied[:apiv1.MaxCloudAllowList]
		}
		if slices.Equal(s.AllowedRegions, copied) {
			next := *s
			next.AllowedRegions = nil
			if next.Empty() {
				a.Settings = nil
			} else {
				a.Settings = &next
			}
			cleared = true
		}
	}
	rec := *l
	rec.RegionsReleasedAt, rec.RegionsCleared = &now, cleared
	a.LegacyAllowLists = &rec
	return true, cleared
}

// ReleaseLegacyRegions clears, once per account, allowed_regions that an
// older controller copied from the credential's region list and nobody
// changed since (cloud_account.legacy_regions_released). Accounts whose
// allowed_regions was their own (Kept) or was edited are left alone.
// Returns the number of accounts whose allowed_regions was cleared.
func (s *Service) ReleaseLegacyRegions(ctx context.Context) (int, error) {
	st, err := s.store()
	if err != nil {
		return 0, err
	}
	var todo []string
	if err := st.View(ctx, func(r *store.ReadTx) error {
		list, err := listAll(r, apiv1.ResourceCloudAccount)
		if err != nil {
			return err
		}
		for _, res := range list {
			a, err := decodeAccount(res)
			if err != nil {
				return err
			}
			if l := a.LegacyAllowLists; l != nil && l.RegionsReleasedAt == nil && slices.Contains(l.Copied, "allowed_regions") {
				todo = append(todo, a.ID)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range todo {
		var cleared bool
		var regions []string
		_, err := s.updateAccount(ctx, systemActor, id, 0, "cloud account no longer limited by the credential's region list",
			func(tx *store.Tx, acc *apiv1.CloudAccount) ([]apiv1.Event, error) {
				changed, c := releaseLegacyRegions(acc, tx.Now())
				if !changed {
					return nil, errNoChange
				}
				cleared, regions = c, acc.LegacyAllowLists.Regions
				return []apiv1.Event{controllerEvent("cloud_account.legacy_regions_released", systemActor,
					apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: acc.ID},
					map[string]any{"credential_ref": acc.CredentialRef, "regions": regions, "cleared": c})}, nil
			})
		if err != nil {
			if !errors.Is(err, errNoChange) {
				s.log.Warn("release legacy cloud regions failed", "account", id, "err", err)
			}
			continue
		}
		if cleared {
			n++
			s.InvalidateCatalog(id)
			s.log.Info("cloud account allowed regions copied from the credential cleared; every region is offered", "account", id,
				"regions", strings.Join(regions, ","))
		} else {
			s.log.Info("cloud account allowed regions were changed after the move from the credential; kept", "account", id)
		}
	}
	return n, nil
}

// errNoChange aborts an updateAccount that has nothing to write.
var errNoChange = errors.New("no change")
