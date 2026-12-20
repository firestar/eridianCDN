package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Legacy allow-lists (ST2 gap): credentials used to carry size and region
// allow-lists (AWS instance_types/regions, Azure vm_sizes/locations, GCP
// machine_types/zones). They are non-secret settings, so they move once
// into the account's CloudAccountSettings (allowed_sizes/allowed_regions)
// and the engine stops passing size lists to the adapters. Region lists
// still scope which regions an adapter reads (deprecated; noted on the
// account as legacy_allow_lists).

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

// withoutLegacySizes returns data without the provider's size list, so
// adapters never read it (account allowed_sizes is the allow-list).
func withoutLegacySizes(p apiv1.CloudProvider, data []byte) []byte {
	_, sk := legacyKeys(p)
	if sk == "" {
		return data
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	if _, ok := m[sk]; !ok {
		return data
	}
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

// migrateLegacy fills a's empty allow-lists from the credential's lists
// and records the move. It reports whether a changed.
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
	move("allowed_regions", regions, &next.AllowedRegions)
	move("allowed_sizes", sizes, &next.AllowedSizes)
	if len(next.AllowedRegions) > apiv1.MaxCloudAllowList {
		next.AllowedRegions = next.AllowedRegions[:apiv1.MaxCloudAllowList]
	}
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

// errNoChange aborts an updateAccount that has nothing to write.
var errNoChange = errors.New("no change")
