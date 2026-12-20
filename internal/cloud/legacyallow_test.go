package cloud_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/config"
	"eridian/internal/store"
)

// seedAccount stores an account as an older controller would have (no
// connect check), so legacy credential files can be migrated without a
// provider.
func (f *fixture) seedAccount(p apiv1.CloudProvider, name, ref string, set *apiv1.CloudAccountSettings) apiv1.CloudAccount {
	f.t.Helper()
	now := time.Now().UTC()
	a := apiv1.CloudAccount{Schema: apiv1.SchemaCloudAccount, ID: apiv1.NewID(apiv1.PrefixCloudAccount), Provider: p, Name: name,
		CredentialRef: ref, Status: apiv1.CloudConnected, Settings: set, CreatedBy: f.owner.ID, CreatedAt: now, UpdatedAt: now}
	doc, _ := json.Marshal(a)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceCloudAccount, a.ID, doc, store.Change{Actor: f.owner, Summary: "seed"})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// ST2 gap: allow-lists in credential files move once into the account's
// non-secret settings.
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
		!slices.Equal(a.Settings.AllowedRegions, []string{"eu-central-1", "us-east-1"}) || a.Settings.Schema != apiv1.SchemaCloudAccountSettings {
		t.Fatalf("aws settings: %+v", a.Settings)
	}
	if l := a.LegacyAllowLists; l == nil || l.MigratedAt.IsZero() || !slices.Equal(l.Copied, []string{"allowed_regions", "allowed_sizes"}) || len(l.Kept) != 0 {
		t.Fatalf("aws record: %+v", l)
	}
	g := get(gcp.ID)
	if g.Settings == nil || !slices.Equal(g.Settings.AllowedSizes, []string{"e2-medium"}) || !slices.Equal(g.Settings.AllowedRegions, []string{"us-central1-a"}) {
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
