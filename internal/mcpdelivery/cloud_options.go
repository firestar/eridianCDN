package mcpdelivery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Server options of a cloud account's stored credential (v32): the
// non-secret settings kept inside the sealed credential (Azure: OS disk
// type, public IPv4, SSH key). They are read and changed through
// /api/v1/credentials/{id}/options; the secret never passes through MCP.
// Location and VM size allow-lists are the account's allowed_regions and
// allowed_sizes (eridian_cloud_account_settings); locations and vm_sizes
// here only clear a legacy list.

// CloudAccountOptionsIn shows or changes an account's server options;
// omitted fields keep their value.
type CloudAccountOptionsIn struct {
	AccountID        string    `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	VMSizes          *[]string `json:"vm_sizes,omitempty" jsonschema:"deprecated: only [] to clear a legacy VM size list kept in the credential (it is ignored); allow sizes with eridian_cloud_account_settings allowed_sizes"`
	DiskSKU          *string   `json:"disk_sku,omitempty" jsonschema:"Azure OS disk type: Premium_LRS (default), StandardSSD_LRS or Standard_LRS"`
	PublicIP         *bool     `json:"public_ip,omitempty" jsonschema:"give each new server a static public IPv4 (default true)"`
	Locations        *[]string `json:"locations,omitempty" jsonschema:"deprecated: only [] to clear a legacy location list kept in the credential (it is ignored; every location is offered); limit locations with eridian_cloud_account_settings allowed_regions"`
	SSHPublicKey     *string   `json:"ssh_public_key,omitempty" jsonschema:"OpenSSH public key installed for the Linux administrator; \"\" removes it (public key only, never a private key)"`
	ExpectedRevision uint64    `json:"expected_revision,omitempty" jsonschema:"fail unless the stored credential is still at this revision"`
	Confirm          string    `json:"confirm,omitempty"`
}

func (in *CloudAccountOptionsIn) patch() apiv1.CloudAzureOptionsPatch {
	return apiv1.CloudAzureOptionsPatch{Locations: in.Locations, VMSizes: in.VMSizes, DiskSKU: in.DiskSKU, PublicIP: in.PublicIP,
		SSHPublicKey: in.SSHPublicKey}
}

// CloudAccountOptionsPreview is the account, its current options and the
// options after the change.
type CloudAccountOptionsPreview struct {
	Account apiv1.CloudAccount       `json:"account"`
	Current apiv1.CredentialOptions  `json:"current"`
	Next    *apiv1.CloudAzureOptions `json:"next,omitempty"`
	Changed []string                 `json:"changed,omitempty"`
	// SharedWith lists other accounts using the same stored credential:
	// they get the change too.
	SharedWith []string `json:"shared_with,omitempty"`
}

// credentialOptions reads the options of account a's stored credential.
func credentialOptions(ctx context.Context, c *mcpserver.Call, a apiv1.CloudAccount) (apiv1.CredentialOptions, error) {
	var o apiv1.CredentialOptions
	if a.CredentialSource != apiv1.CredentialFromConsole {
		return o, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cloud account %s uses the configured credential reference %q; its options are not editable "+
			"(only a stored credential's are: store one with eridian_credential_change and connect the account with it)", a.ID, a.CredentialRef).WithField("account_id").WithDetail("reason", "not_stored")
	}
	if !hasCredentialOptions(a.Provider) {
		return o, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cloud account %s (%s) has no editable server options; only Azure credentials do",
			a.ID, a.Provider).WithField("account_id").WithDetail("reason", "no_options")
	}
	err := get(ctx, c, "/api/v1/credentials/"+esc(a.CredentialRef)+"/options", nil, &o)
	return o, err
}

// hasCredentialOptions reports whether p's stored credentials have
// editable server options (registry capability, v49: Azure only).
func hasCredentialOptions(p apiv1.CloudProvider) bool {
	s, ok := apiv1.CloudProviderSpecOf(p)
	return ok && s.Caps.CredentialOptions
}

func (m *module) cloudAccountOptions(ctx context.Context, c *mcpserver.Call, in CloudAccountOptionsIn) (Change[CloudAccountOptionsPreview, apiv1.CredentialOptions], error) {
	type out = Change[CloudAccountOptionsPreview, apiv1.CredentialOptions]
	if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
		return out{}, err
	}
	var pv CloudAccountOptionsPreview
	if err := get(ctx, c, "/api/v1/cloud-accounts/"+esc(in.AccountID), nil, &pv.Account); err != nil {
		return out{}, err
	}
	a := pv.Account
	if in.VMSizes != nil && len(*in.VMSizes) > 0 {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument,
			"vm_sizes: VM sizes are no longer kept in the credential; set allowed_sizes with eridian_cloud_account_settings").
			WithField("vm_sizes").WithDetail("reason", "moved_to_account_settings")
	}
	if in.Locations != nil && len(*in.Locations) > 0 {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument,
			"locations: locations are no longer kept in the credential; every location is offered. To limit them, set allowed_regions with eridian_cloud_account_settings").
			WithField("locations").WithDetail("reason", "moved_to_account_settings")
	}
	cur, err := credentialOptions(ctx, c, a)
	if err != nil {
		return out{}, err
	}
	pv.Current = cur
	if err := expect(apiv1.ResourceStoredCredential, cur.ID, in.ExpectedRevision, cur.Revision); err != nil {
		return out{}, err
	}
	var ap apiv1.Page[apiv1.CloudAccount]
	if err := get(ctx, c, "/api/v1/cloud-accounts", nil, &ap); err != nil {
		return out{}, err
	}
	for _, o := range ap.Items {
		if o.ID != a.ID && o.CredentialRef == a.CredentialRef {
			pv.SharedWith = append(pv.SharedWith, o.ID)
		}
	}
	var opts apiv1.CloudAzureOptions
	if err := json.Unmarshal(cur.Options, &opts); err != nil {
		return out{}, apiv1.NewError(apiv1.CodeInternal, "controller returned unreadable Azure options")
	}
	// Preview locally: the identity comes from the options, the secret is a
	// placeholder (it never leaves the controller) so Validate can run.
	sec := apiv1.CloudAzureSecret{TenantID: opts.TenantID, ClientID: opts.ClientID, ClientSecret: "preview-placeholder",
		SubscriptionID: opts.SubscriptionID, ResourceGroup: opts.ResourceGroup, Locations: opts.Locations, VMSizes: opts.VMSizes,
		SSHPublicKey: opts.SSHPublicKey}
	if opts.DiskSKU != apiv1.AzureDiskSKUs[0] {
		sec.DiskSKU = opts.DiskSKU
	}
	if !opts.PublicIP {
		f := false
		sec.PublicIP = &f
	}
	p := in.patch()
	pv.Changed = p.Apply(&sec)
	show := func(o apiv1.CloudAzureOptions) string {
		sizes := "sizes: account settings (allowed_sizes)"
		if len(o.VMSizes) > 0 {
			sizes = fmt.Sprintf("legacy VM size list ignored, moved to account settings (%s)", strings.Join(o.VMSizes[:min(len(o.VMSizes), 6)], ", "))
		}
		locs := "every location (account allowed_regions limits)"
		if len(o.Locations) > 0 {
			locs = "legacy location list ignored (" + strings.Join(o.Locations, ", ") + "); every location (account allowed_regions limits)"
		}
		ssh := "no SSH key"
		if o.SSHPublicKey != "" {
			ssh = "SSH key set"
		}
		return fmt.Sprintf("%s; disk %s; public IPv4 %t; %s; %s", sizes, o.DiskSKU, o.PublicIP, locs, ssh)
	}
	if len(pv.Changed) == 0 {
		return out{Applied: false, Preview: pv, Impact: Impact{Action: "show server options of cloud account " + a.ID + " (" + a.Name + ")",
			Summary: []string{show(opts) + fmt.Sprintf(" (stored credential %s revision %d)", cur.ID, cur.Revision)}}}, nil
	}
	if err := sec.Validate(); err != nil {
		if ae, ok := err.(*apiv1.Error); ok && strings.HasPrefix(ae.Field, "data.") {
			f := strings.TrimPrefix(ae.Field, "data.")
			return out{}, apiv1.NewError(ae.Code, f+strings.TrimPrefix(ae.Message, ae.Field)).WithField(f)
		}
		return out{}, err
	}
	next := sec.AzureOptions()
	pv.Next = &next
	imp := Impact{Action: "change server options of cloud account " + a.ID + " (" + a.Name + ")",
		Summary: []string{"now: " + show(opts), "next: " + show(next), "changed: " + strings.Join(pv.Changed, ", "),
			"applies to new servers only; existing servers are not changed. The client secret stays as stored."}}
	if len(pv.SharedWith) > 0 {
		imp.Warnings = append(imp.Warnings, "the stored credential is shared: accounts "+strings.Join(pv.SharedWith, ", ")+" get the same options")
	}
	if !next.PublicIP && opts.PublicIP {
		imp.Warnings = append(imp.Warnings, "new servers get no public IPv4: the controller dials them over SSH/WinRM, so it must be able to route to the subnet (VPN or peering)")
	}
	body := apiv1.CredentialOptionsUpdate{Schema: apiv1.SchemaCredentialOptionsUpdate}
	body.Options, _ = json.Marshal(p)
	return run(ctx, m, c, in.Confirm, plan[CloudAccountOptionsPreview, apiv1.CredentialOptions]{impact: imp, preview: pv,
		bind: []any{a.ID, cur.ID, cur.Revision, p},
		apply: func(ctx context.Context, _ string) (apiv1.CredentialOptions, error) {
			var res apiv1.CredentialOptions
			err := send(ctx, c, http.MethodPatch, "/api/v1/credentials/"+esc(cur.ID)+"/options", cur.Revision, body, &res)
			return res, err
		}})
}
