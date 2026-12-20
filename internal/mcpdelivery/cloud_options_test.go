package mcpdelivery_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
	"eridian/internal/store"
)

// TestCloudAccountOptionsTool: an Azure account's server options (v32) are
// read and changed through MCP and the /api/v1/credentials/{id}/options
// endpoint without the client secret passing or being lost.
func TestCloudAccountOptionsTool(t *testing.T) {
	f := newFixture(t, withAzure)
	const secret = "good-azure-secret-0001"
	data, _ := json.Marshal(apiv1.CloudAzureSecret{TenantID: "contoso.onmicrosoft.com", ClientID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		ClientSecret: secret, ResourceGroup: "eridian-nodes"})
	var e apiv1.StoredCredential
	f.owner.ok("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindAzure,
		Name: "Azure dev", Data: data, CredentialReauth: apiv1.CredentialReauth{Password: ownerPassword}}, nil, &e)
	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudAzure,
		Name: "Azure dev", CredentialRef: e.ID}, nil, &acc)
	var cfgAcc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudFake,
		Name: "Sandbox", CredentialRef: "fake-main"}, nil, &cfgAcc)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	var outputs []string
	keep := func(v any) { outputs = append(outputs, jsonOf(v)) }

	// The account detail carries the options; nothing secret.
	var ad mcpdelivery.CloudAccountDetail
	ed.call("eridian_cloud_account", map[string]any{"account_id": acc.ID}, &ad)
	keep(ad)
	var cur apiv1.CloudAzureOptions
	if ad.Options == nil || json.Unmarshal(ad.Options.Options, &cur) != nil || len(cur.VMSizes) != 0 || cur.DiskSKU != "Premium_LRS" || !cur.PublicIP {
		t.Fatalf("account options = %s", jsonOf(ad))
	}

	// Show without fields: no confirmation, nothing applied.
	var show change
	ed.call("eridian_cloud_account_options", map[string]any{"account_id": acc.ID}, &show)
	keep(show)
	if show.Applied || show.Confirmation != nil || !strings.Contains(strings.Join(show.Impact.Summary, " "), "allowed_sizes") {
		t.Fatalf("show = %+v", show)
	}

	// Change behind a confirmation.
	args := map[string]any{"account_id": acc.ID, "disk_sku": "StandardSSD_LRS", "public_ip": false}
	pv := ed.preview("eridian_cloud_account_options", args)
	keep(pv)
	var pp mcpdelivery.CloudAccountOptionsPreview
	must(t, json.Unmarshal(pv.Preview, &pp))
	if pp.Next == nil || len(pp.Changed) != 2 || pp.Next.DiskSKU != "StandardSSD_LRS" || pp.Next.PublicIP || !strings.Contains(strings.Join(pv.Impact.Warnings, " "), "public IPv4") {
		t.Fatalf("preview = %s %+v", pv.Preview, pv.Impact)
	}
	// A different argument set does not match the confirmation.
	reason(t, ed.fail("eridian_cloud_account_options", with(with(args, "disk_sku", "Standard_LRS"), "confirm", pv.Confirmation.Code)),
		apiv1.CodeFailedPrecondition, "impact_changed")
	var res apiv1.CredentialOptions
	keep(ed.confirm("eridian_cloud_account_options", args, pv, &res))
	var next apiv1.CloudAzureOptions
	if json.Unmarshal(res.Options, &next) != nil || len(next.VMSizes) != 0 || next.DiskSKU != "StandardSSD_LRS" || next.PublicIP ||
		res.Revision <= e.Revision || res.OptionsUpdatedAt == nil || len(res.Changed) != 2 {
		t.Fatalf("result = %s", jsonOf(res))
	}

	// The stored secret is intact: the provider check still passes.
	var checked apiv1.CloudAccount
	f.owner.ok("GET", "/api/v1/cloud-accounts/"+acc.ID, nil, nil, &checked)
	f.owner.ok("POST", "/api/v1/cloud-accounts/"+acc.ID+"/check", nil, map[string]string{"If-Match": apiv1.ETag(checked.Revision)}, &checked)
	if checked.Status != apiv1.CloudConnected || checked.LastCheck == nil || !checked.LastCheck.OK {
		t.Fatalf("check after options = %s", jsonOf(checked))
	}

	// Invalid values, sizes (moved to account settings), accounts without options.
	reason(t, ed.fail("eridian_cloud_account_options", map[string]any{"account_id": acc.ID, "disk_sku": "Ultra"}), apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_cloud_account_options", map[string]any{"account_id": acc.ID, "vm_sizes": ids("Standard_D2s_v5")}),
		apiv1.CodeInvalidArgument, "moved_to_account_settings")
	reason(t, ed.fail("eridian_cloud_account_options", map[string]any{"account_id": cfgAcc.ID}), apiv1.CodeFailedPrecondition, "not_stored")
	reason(t, ed.fail("eridian_cloud_account_options", map[string]any{"account_id": acc.ID, "public_ip": true, "expected_revision": 1}),
		apiv1.CodeRevisionMismatch, "")

	// The endpoint directly: If-Match required, secret and identity fields refused, unchanged writes nothing.
	p := "/api/v1/credentials/" + e.ID + "/options"
	upd := func(opts string) apiv1.CredentialOptionsUpdate {
		return apiv1.CredentialOptionsUpdate{Schema: apiv1.SchemaCredentialOptionsUpdate, Options: json.RawMessage(opts)}
	}
	if st, b, _ := f.owner.do("PATCH", p, upd(`{"disk_sku":"Standard_LRS"}`), nil); st != 422 {
		t.Fatalf("no If-Match: %d %s", st, b)
	}
	etag := map[string]string{"If-Match": apiv1.ETag(res.Revision)}
	for _, bad := range []string{`{"client_secret":"good-other-secret-01"}`, `{"tenant_id":"other.onmicrosoft.com"}`, `{"disk_sku":"UltraSSD_LRS"}`, `{"vm_sizes":["Standard_D2s_v5"]}`} {
		if st, b, _ := f.owner.do("PATCH", p, upd(bad), etag); st != 400 {
			t.Fatalf("PATCH %s: %d %s", bad, st, b)
		}
	}
	if st, b, _ := f.owner.do("PATCH", p, upd(`{"disk_sku":"Standard_LRS"}`), map[string]string{"If-Match": apiv1.ETag(e.Revision)}); st != 412 {
		t.Fatalf("stale If-Match: %d %s", st, b)
	}
	var same apiv1.CredentialOptions
	f.owner.ok("PATCH", p, upd(`{"public_ip":false}`), etag, &same)
	if same.Revision != res.Revision || len(same.Changed) != 0 {
		t.Fatalf("unchanged update wrote: %s", jsonOf(same))
	}
	var got apiv1.CredentialOptions
	f.owner.ok("GET", p, nil, nil, &got)
	keep(got)

	evs, err := f.st.Events(context.Background(), store.EventQuery{Limit: 1000})
	must(t, err)
	evb := jsonOf(evs)
	if !strings.Contains(evb, `"cloud_account.options_changed"`) || !strings.Contains(evb, "credential options updated") {
		t.Fatalf("options change not audited: %s", evb)
	}
	outputs = append(outputs, evb)
	for _, o := range outputs {
		if strings.Contains(o, secret) || strings.Contains(o, "good-other-secret") {
			t.Fatalf("secret in output: %s", o)
		}
	}
}
