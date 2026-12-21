package cloud

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// CS3 gap: the console's optional Azure options (disk_sku, public_ip)
// reach the adapter's credential format unchanged. ST2 gap: vm_sizes is no
// longer accepted (account allowed_sizes instead).
func TestRenderSecretAzureOptions(t *testing.T) {
	in := `{"tenant_id":"contoso.onmicrosoft.com","client_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","client_secret":"secret-value-123",` +
		`"resource_group":"eridian-nodes","disk_sku":"Standard_LRS","public_ip":false}`
	out, err := renderSecret(apiv1.CloudAzure, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		DiskSKU  string `json:"disk_sku"`
		PublicIP *bool  `json:"public_ip"`
	}
	if err := json.Unmarshal(out, &got); err != nil || got.DiskSKU != "Standard_LRS" || got.PublicIP == nil || *got.PublicIP {
		t.Fatalf("rendered %s (%v)", out, err)
	}
	sized := in[:len(in)-1] + `,"vm_sizes":["Standard_D2s_v5"]}`
	if _, err := renderSecret(apiv1.CloudAzure, json.RawMessage(sized)); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || errorField(err) != "data.vm_sizes" {
		t.Fatalf("vm_sizes in a new credential: %v", err)
	}
	// Omitted options stay omitted (adapter defaults: all sizes, Premium, public IP).
	out, err = renderSecret(apiv1.CloudAzure, json.RawMessage(`{"tenant_id":"contoso.onmicrosoft.com","client_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",`+
		`"client_secret":"secret-value-123","resource_group":"eridian-nodes"}`))
	var raw map[string]any
	if err != nil || json.Unmarshal(out, &raw) != nil || raw["vm_sizes"] != nil || raw["disk_sku"] != nil || raw["public_ip"] != nil {
		t.Fatalf("defaults %s (%v)", out, err)
	}
	if _, err := renderSecret(apiv1.CloudAzure, json.RawMessage(`{"tenant_id":"contoso.onmicrosoft.com","client_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",`+
		`"client_secret":"secret-value-123","resource_group":"eridian-nodes","disk_sku":"Ultra"}`)); err == nil {
		t.Fatal("bad disk_sku accepted")
	}
}

// ST2 gap and 1.1.1: adapters no longer see size or region allow-lists
// from the credential (every region is offered; allowed_regions and
// allowed_sizes are the limits); secrets and other fields pass unchanged.
func TestWithoutLegacyLists(t *testing.T) {
	in := []byte(`{"access_key_id":"AKIA","regions":["us-east-1"],"instance_types":["t3.medium"]}`)
	out := withoutLegacyLists(apiv1.CloudAWS, in)
	var m map[string]any
	if json.Unmarshal(out, &m) != nil || m["instance_types"] != nil || m["regions"] != nil || m["access_key_id"] != "AKIA" {
		t.Fatalf("aws: %s", out)
	}
	if r, s := legacyAllowLists(apiv1.CloudAWS, in); len(r) != 1 || len(s) != 1 || s[0] != "t3.medium" {
		t.Fatalf("lists: %v %v", r, s)
	}
	for p, keys := range map[apiv1.CloudProvider][2]string{apiv1.CloudAzure: {"locations", "vm_sizes"}, apiv1.CloudGCP: {"zones", "machine_types"}} {
		for _, k := range keys {
			if out := withoutLegacyLists(p, []byte(`{"x":1,"`+k+`":["a"]}`)); string(out) != `{"x":1}` {
				t.Fatalf("%s %s: %s", p, k, out)
			}
		}
		if out := withoutLegacyLists(p, []byte(`{"x":1,"`+keys[0]+`":["a"],"`+keys[1]+`":["b"]}`)); string(out) != `{"x":1}` {
			t.Fatalf("%s both: %s", p, out)
		}
	}
	// Not JSON (fake provider data), no list, or another provider's key:
	// unchanged bytes.
	for _, raw := range []string{`not json`, `{"access_key_id":"AKIA"}`, `{"zones":["a"]}`} {
		if out := withoutLegacyLists(apiv1.CloudAWS, []byte(raw)); string(out) != raw {
			t.Fatalf("changed %q -> %q", raw, out)
		}
	}
	if out := withoutLegacyLists(apiv1.CloudFake, []byte(`{"regions":["a"]}`)); string(out) != `{"regions":["a"]}` {
		t.Fatalf("fake provider changed: %s", out)
	}
}

// 1.1.1: new credentials may not carry a region, location or zone list;
// the error points at the account's allowed_regions.
func TestRenderSecretRegionsMoved(t *testing.T) {
	for _, c := range []struct {
		p     apiv1.CloudProvider
		data  string
		field string
	}{
		{apiv1.CloudAWS, `{"access_key_id":"AKIAEXAMPLEEXAMPLE01","secret_access_key":"not-a-real-secret-0001","regions":["us-east-1"]}`, "data.regions"},
		{apiv1.CloudAzure, `{"tenant_id":"contoso.onmicrosoft.com","client_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","client_secret":"secret-value-123",` +
			`"resource_group":"eridian-nodes","locations":["westeurope"]}`, "data.locations"},
		{apiv1.CloudGCP, `{"service_account_key":"{}","zones":["us-central1-a"]}`, "data.zones"},
	} {
		_, err := renderSecret(c.p, json.RawMessage(c.data))
		if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || errorField(err) != c.field || !strings.Contains(err.Error(), "allowed_regions") {
			t.Fatalf("%s: %v", c.p, err)
		}
	}
	// An empty list is no list.
	if _, err := renderSecret(apiv1.CloudAWS, json.RawMessage(`{"access_key_id":"AKIAEXAMPLEEXAMPLE01","secret_access_key":"not-a-real-secret-0001","regions":[]}`)); err != nil {
		t.Fatalf("empty regions: %v", err)
	}
}

// The v1 catalog keeps offering migrated sizes outside the adapter's
// default short list; other allow-lists leave the credential alone.
func TestWithAccountSizes(t *testing.T) {
	in := []byte(`{"access_key_id":"AKIA"}`)
	a := apiv1.CloudAccount{Provider: apiv1.CloudAWS,
		Settings:         &apiv1.CloudAccountSettings{AllowedSizes: []string{"r6i.large"}},
		LegacyAllowLists: &apiv1.CloudLegacyAllowLists{Sizes: []string{"r6i.large", "t3.medium"}}}
	var m map[string]any
	if out := withAccountSizes(a, in); json.Unmarshal(out, &m) != nil || m["access_key_id"] != "AKIA" || len(m["instance_types"].([]any)) != 1 {
		t.Fatalf("migrated: %s", out)
	}
	for _, mod := range []func(*apiv1.CloudAccount){
		func(a *apiv1.CloudAccount) { a.LegacyAllowLists = nil },
		func(a *apiv1.CloudAccount) { a.Settings = &apiv1.CloudAccountSettings{AllowedSizes: []string{"r6i.*"}} },
		func(a *apiv1.CloudAccount) { a.Settings = nil },
	} {
		b := a
		mod(&b)
		if out := withAccountSizes(b, in); string(out) != string(in) {
			t.Fatalf("changed: %s", out)
		}
	}
}

// mergeAzureOptions refuses new vm_sizes and locations but clears legacy
// ones.
func TestAzureOptionsVMSizesMoved(t *testing.T) {
	stored := []byte(`{"tenant_id":"contoso.onmicrosoft.com","client_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","client_secret":"secret-value-123",` +
		`"resource_group":"eridian-nodes","vm_sizes":["Standard_D2s_v5"],"locations":["westeurope"]}`)
	if _, _, err := mergeAzureOptions(stored, json.RawMessage(`{"vm_sizes":["Standard_D4s_v5"]}`)); errorField(err) != "options.vm_sizes" {
		t.Fatalf("set vm_sizes: %v", err)
	}
	if _, _, err := mergeAzureOptions(stored, json.RawMessage(`{"locations":["eastus"]}`)); errorField(err) != "options.locations" ||
		!strings.Contains(err.Error(), "allowed_regions") {
		t.Fatalf("set locations: %v", err)
	}
	out, changed, err := mergeAzureOptions(stored, json.RawMessage(`{"vm_sizes":[],"locations":[],"disk_sku":"Standard_LRS"}`))
	var m map[string]any
	if err != nil || json.Unmarshal(out, &m) != nil || m["vm_sizes"] != nil || m["locations"] != nil || len(changed) != 3 {
		t.Fatalf("clear: %s %v %v", out, changed, err)
	}
	// Other options leave a legacy list alone (it is ignored anyway).
	out, _, err = mergeAzureOptions(stored, json.RawMessage(`{"public_ip":false}`))
	if err != nil || json.Unmarshal(out, &m) != nil || m["locations"] == nil {
		t.Fatalf("other option: %s %v", out, err)
	}
}
