package cloud_test

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/aws/awsmock"
	"eridian/internal/config"
	"eridian/internal/store"
)

// seedAccount stores an account as an older controller would have (no
// connect check), so legacy credential files can be migrated without a
// provider.
func (f *fixture) seedAccount(p apiv1.CloudProvider, name, ref string, set *apiv1.CloudAccountSettings) apiv1.CloudAccount {
	return f.seedLegacy(p, name, ref, set, nil)
}

// seedLegacy is seedAccount with a recorded move of credential lists.
func (f *fixture) seedLegacy(p apiv1.CloudProvider, name, ref string, set *apiv1.CloudAccountSettings, l *apiv1.CloudLegacyAllowLists) apiv1.CloudAccount {
	f.t.Helper()
	now := time.Now().UTC()
	a := apiv1.CloudAccount{Schema: apiv1.SchemaCloudAccount, ID: apiv1.NewID(apiv1.PrefixCloudAccount), Provider: p, Name: name,
		CredentialRef: ref, Status: apiv1.CloudConnected, Settings: set, LegacyAllowLists: l, CreatedBy: f.owner.ID, CreatedAt: now, UpdatedAt: now}
	doc, _ := json.Marshal(a)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceCloudAccount, a.ID, doc, store.Change{Actor: f.owner, Summary: "seed"})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// ST2 gap: size allow-lists in credential files move once into the
// account's non-secret settings; region lists are only recorded (1.1.1:
// they no longer limit anything, so nothing is copied).
func TestMigrateLegacyAllowLists(t *testing.T) {
	f := newFixture(t)
	f.cfg.Credentials = append(f.cfg.Credentials,
		config.CloudCredential{Name: "aws-legacy", Provider: apiv1.CloudAWS, File: f.secretFile("aws-legacy.json",
			`{"access_key_id":"AKIAEXAMPLEEXAMPLE01","secret_access_key":"not-a-real-secret-0001",`+
				`"regions":["us-east-1","eu-central-1"],"instance_types":["t3.medium","m7g.large"]}`, 0o600)},
		config.CloudCredential{Name: "gcp-legacy", Provider: apiv1.CloudGCP, File: f.secretFile("gcp-legacy.json",
			`{"type":"service_account","project_id":"p","zones":["us-central1-a"],"machine_types":["e2-medium"]}`, 0o600)},
		config.CloudCredential{Name: "azure-legacy", Provider: apiv1.CloudAzure, File: f.secretFile("azure-legacy.json",
			`{"tenant_id":"contoso.onmicrosoft.com","vm_sizes":["Standard_D2s_v5"]}`, 0o600)},
	)
	aws := f.seedAccount(apiv1.CloudAWS, "aws legacy", "aws-legacy", nil)
	gcp := f.seedAccount(apiv1.CloudGCP, "gcp legacy", "gcp-legacy", nil)
	// The account already has its own size list: it is kept.
	az := f.seedAccount(apiv1.CloudAzure, "azure legacy", "azure-legacy", &apiv1.CloudAccountSettings{AllowedSizes: []string{"Standard_B*"}})
	plain := f.seedAccount(apiv1.CloudAWS, "aws plain", "aws-main", nil)

	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(f.opts, f.fp))
	n, err := f.svc.MigrateLegacyAllowLists(f.ctx)
	if err != nil || n != 3 {
		t.Fatalf("migrated %d accounts (%v), want 3", n, err)
	}
	get := func(id string) apiv1.CloudAccount {
		a, err := f.svc.GetAccount(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := get(aws.ID)
	if a.Settings == nil || !slices.Equal(a.Settings.AllowedSizes, []string{"m7g.large", "t3.medium"}) ||
		len(a.Settings.AllowedRegions) != 0 || a.Settings.Schema != apiv1.SchemaCloudAccountSettings {
		t.Fatalf("aws settings: %+v", a.Settings)
	}
	if l := a.LegacyAllowLists; l == nil || l.MigratedAt.IsZero() || !slices.Equal(l.Copied, []string{"allowed_sizes"}) || len(l.Kept) != 0 ||
		!slices.Equal(l.Regions, []string{"eu-central-1", "us-east-1"}) || l.RegionsReleasedAt != nil {
		t.Fatalf("aws record: %+v", l)
	}
	g := get(gcp.ID)
	if g.Settings == nil || !slices.Equal(g.Settings.AllowedSizes, []string{"e2-medium"}) || len(g.Settings.AllowedRegions) != 0 ||
		!slices.Equal(g.LegacyAllowLists.Regions, []string{"us-central1-a"}) {
		t.Fatalf("gcp settings: %+v", g.Settings)
	}
	z := get(az.ID)
	if z.Settings == nil || !slices.Equal(z.Settings.AllowedSizes, []string{"Standard_B*"}) || z.LegacyAllowLists == nil ||
		!slices.Equal(z.LegacyAllowLists.Kept, []string{"allowed_sizes"}) || !slices.Equal(z.LegacyAllowLists.Sizes, []string{"Standard_D2s_v5"}) {
		t.Fatalf("azure kept: %+v %+v", z.Settings, z.LegacyAllowLists)
	}
	if p := get(plain.ID); p.Settings != nil || p.LegacyAllowLists != nil {
		t.Fatalf("account without lists changed: %+v", p)
	}
	if evs := f.events("cloud_account.allow_lists_migrated"); len(evs) != 3 {
		t.Fatalf("events: %d", len(evs))
	}

	// One-time: clearing the settings afterwards sticks across restarts.
	if _, err := f.svc.PutAccountSettings(f.ctx, f.owner, aws.ID, a.Revision, apiv1.CloudAccountSettings{}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.MigrateLegacyAllowLists(f.ctx); err != nil || n != 0 {
		t.Fatalf("second run migrated %d (%v)", n, err)
	}
	if a := get(aws.ID); a.Settings != nil || a.LegacyAllowLists == nil {
		t.Fatalf("cleared settings came back: %+v", a.Settings)
	}
	f.assertNoSecrets()
	for _, ev := range f.events("") {
		if b, _ := json.Marshal(ev); strings.Contains(string(b), "not-a-real-secret-0001") {
			t.Fatal("credential secret in an event")
		}
	}
}

// 1.1.1: allowed_regions an older controller copied from the credential's
// region list is cleared once (the account then sees every region);
// a list the account had of its own, or one changed since, is kept.
func TestReleaseLegacyRegions(t *testing.T) {
	f := newFixture(t)
	at := time.Now().UTC().Add(-time.Hour)
	two := []string{"eu-central-1", "us-east-1"}
	// Copied regions and sizes: regions cleared, sizes kept.
	both := f.seedLegacy(apiv1.CloudAWS, "copied both", "aws-main",
		&apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: two, AllowedSizes: []string{"t3.medium"}},
		&apiv1.CloudLegacyAllowLists{MigratedAt: at, Regions: two, Sizes: []string{"t3.medium"}, Copied: []string{"allowed_regions", "allowed_sizes"}})
	// Copied regions only: settings become empty.
	only := f.seedLegacy(apiv1.CloudGCP, "copied regions", "gcp-x",
		&apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: []string{"us-central1-a"}},
		&apiv1.CloudLegacyAllowLists{MigratedAt: at, Regions: []string{"us-central1-a"}, Copied: []string{"allowed_regions"}})
	// The account's own list (Kept): untouched, not even recorded.
	kept := f.seedLegacy(apiv1.CloudAWS, "kept", "aws-main",
		&apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: []string{"eu-*"}},
		&apiv1.CloudLegacyAllowLists{MigratedAt: at, Regions: two, Kept: []string{"allowed_regions"}})
	// Copied, then changed by the user: kept, review recorded.
	edited := f.seedLegacy(apiv1.CloudAzure, "edited", "azure-x",
		&apiv1.CloudAccountSettings{Schema: apiv1.SchemaCloudAccountSettings, AllowedRegions: []string{"westeurope"}},
		&apiv1.CloudLegacyAllowLists{MigratedAt: at, Regions: []string{"westeurope", "eastus"}, Copied: []string{"allowed_regions"}})
	plain := f.seedAccount(apiv1.CloudAWS, "plain", "aws-main", &apiv1.CloudAccountSettings{AllowedRegions: two})

	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(f.opts, f.fp))
	n, err := f.svc.ReleaseLegacyRegions(f.ctx)
	if err != nil || n != 2 {
		t.Fatalf("released %d accounts (%v), want 2", n, err)
	}
	get := func(id string) apiv1.CloudAccount {
		a, err := f.svc.GetAccount(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	b := get(both.ID)
	if b.Settings == nil || len(b.Settings.AllowedRegions) != 0 || !slices.Equal(b.Settings.AllowedSizes, []string{"t3.medium"}) {
		t.Fatalf("copied both: %+v", b.Settings)
	}
	if l := b.LegacyAllowLists; l.RegionsReleasedAt == nil || !l.RegionsCleared || !slices.Equal(l.Regions, two) || !l.MigratedAt.Equal(at) {
		t.Fatalf("copied both record: %+v", l)
	}
	if o := get(only.ID); o.Settings != nil || !o.LegacyAllowLists.RegionsCleared {
		t.Fatalf("copied regions: %+v %+v", o.Settings, o.LegacyAllowLists)
	}
	if k := get(kept.ID); !slices.Equal(k.Settings.AllowedRegions, []string{"eu-*"}) || k.LegacyAllowLists.RegionsReleasedAt != nil || !k.UpdatedAt.Equal(kept.UpdatedAt) {
		t.Fatalf("kept changed: %+v %+v", k.Settings, k.LegacyAllowLists)
	}
	e := get(edited.ID)
	if !slices.Equal(e.Settings.AllowedRegions, []string{"westeurope"}) || e.LegacyAllowLists.RegionsReleasedAt == nil || e.LegacyAllowLists.RegionsCleared {
		t.Fatalf("edited: %+v %+v", e.Settings, e.LegacyAllowLists)
	}
	if p := get(plain.ID); !slices.Equal(p.Settings.AllowedRegions, two) || !p.UpdatedAt.Equal(plain.UpdatedAt) {
		t.Fatalf("account without a record changed: %+v", p.Settings)
	}
	evs := f.events("cloud_account.legacy_regions_released")
	if len(evs) != 3 {
		t.Fatalf("events: %d", len(evs))
	}
	cleared := 0
	for _, ev := range evs {
		var d struct {
			Cleared bool     `json:"cleared"`
			Regions []string `json:"regions"`
		}
		if json.Unmarshal(ev.Data, &d) != nil || len(d.Regions) == 0 {
			t.Fatalf("event data: %s", ev.Data)
		}
		if d.Cleared {
			cleared++
		}
	}
	if cleared != 2 {
		t.Fatalf("cleared events: %d", cleared)
	}

	// Once only: the user sets the old list again; a restart keeps it.
	if _, err := f.svc.PutAccountSettings(f.ctx, f.owner, both.ID, b.Revision,
		apiv1.CloudAccountSettings{AllowedRegions: two, AllowedSizes: []string{"t3.medium"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.ReleaseLegacyRegions(f.ctx); err != nil || n != 0 {
		t.Fatalf("second run released %d (%v)", n, err)
	}
	if b := get(both.ID); !slices.Equal(b.Settings.AllowedRegions, two) {
		t.Fatalf("user's list cleared again: %+v", b.Settings)
	}
	if evs := f.events("cloud_account.legacy_regions_released"); len(evs) != 3 {
		t.Fatalf("events after second run: %d", len(evs))
	}
}

// 1.1.1: an AWS credential that still names regions no longer limits the
// account: the engine strips the list, so the adapter asks DescribeRegions
// for every region (opt-in regions not enabled show as unavailable).
func TestCredentialRegionsIgnored(t *testing.T) {
	f := newFixture(t)
	mock := awsmock.New()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	f.cfg.Credentials = append(f.cfg.Credentials, config.CloudCredential{Name: "aws-listed", Provider: apiv1.CloudAWS,
		File: f.secretFile("aws-listed.json", `{"access_key_id":"`+awsmock.AccessKey+`","secret_access_key":"`+awsmock.Secret+`",`+
			`"regions":["eu-central-1"],"instance_types":["t3.medium"]}`, 0o600)})
	a := f.seedAccount(apiv1.CloudAWS, "aws listed", "aws-listed", nil)
	p := aws.New(aws.Options{Endpoint: awsmock.Endpoint(srv.URL), HTTPClient: srv.Client(), Backoff: time.Millisecond})
	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(f.opts, p))
	if _, err := f.svc.MigrateLegacyAllowLists(f.ctx); err != nil {
		t.Fatal(err)
	}
	list, err := f.svc.RegionList(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]apiv1.CloudRegionInfo{}
	for _, r := range list.Regions {
		by[r.ID] = r
	}
	if len(list.Regions) != 5 || !by["us-east-1"].Available || !by["eu-central-1"].Available || !by["us-west-2"].Available {
		t.Fatalf("regions: %+v", list.Regions)
	}
	if r := by["af-south-1"]; r.Available || r.Reason != apiv1.RegionOptInRequired {
		t.Fatalf("opt-in region: %+v", r)
	}
	if mock.Count("DescribeRegions") == 0 {
		t.Fatal("DescribeRegions not called")
	}
	if got := f.events("cloud_account.allow_lists_migrated"); len(got) != 1 {
		t.Fatalf("migrated events: %d", len(got))
	}
	if acc, _ := f.svc.GetAccount(f.ctx, a.ID); acc.Settings == nil || len(acc.Settings.AllowedRegions) != 0 {
		t.Fatalf("regions copied into settings: %+v", acc.Settings)
	}
}
