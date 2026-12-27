package mcpdelivery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// CloudOverview lists providers and connected accounts, with the
// controller's provisioning readiness (v28).
type CloudOverview struct {
	Providers []apiv1.CloudProviderInfo `json:"providers"`
	Accounts  []apiv1.CloudAccount      `json:"accounts"`
	Readiness *apiv1.CloudReadiness     `json:"readiness,omitempty"`
	// Settings are the controller-wide cloud settings (absent when the
	// controller has none).
	Settings *apiv1.CloudSettings `json:"settings,omitempty" jsonschema:"high-cost threshold and catalog/price cache TTLs; change them with eridian_cloud_settings"`
	Note     string               `json:"note"`
}

// CloudAccountConnectIn connects an account.
type CloudAccountConnectIn struct {
	Provider string `json:"provider" jsonschema:"cloud provider"`
	Name     string `json:"name" jsonschema:"display name, unique per provider"`
	AuthRef  string `json:"auth_ref" jsonschema:"stored credential of kind cloud.<provider> (scred_..., eridian_credentials) or a configured credential name (eridian_cloud_accounts providers[].credential_refs); never the secret itself"`
	Confirm  string `json:"confirm,omitempty"`
}

// CloudConnectPreview is what connecting stores.
type CloudConnectPreview struct {
	Provider string               `json:"provider"`
	Name     string               `json:"name"`
	AuthRef  string               `json:"auth_ref"`
	Existing []apiv1.CloudAccount `json:"existing" jsonschema:"accounts of the provider already connected"`
}

// CloudAccountIn names an account.
type CloudAccountIn struct {
	AccountID  string `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	Catalog    bool   `json:"catalog,omitempty" jsonschema:"include the v1 catalog of every region at once (slow on large accounts; prefer eridian_cloud_catalog per region)"`
	Regions    bool   `json:"regions,omitempty" jsonschema:"include every region the account sees, opt-in ones marked unavailable (catalog v2)"`
	Dependents bool   `json:"dependents,omitempty" jsonschema:"include servers created through the account that may still exist"`
}

// CloudAccountDetail is an account with optional catalog and dependents.
type CloudAccountDetail struct {
	Account    apiv1.CloudAccount     `json:"account"`
	Catalog    *apiv1.CloudCatalog    `json:"catalog,omitempty"`
	Regions    *apiv1.CloudRegionList `json:"regions,omitempty"`
	Dependents []apiv1.CloudServer    `json:"dependents,omitempty"`
	// Options are the server options of the account's stored credential
	// (v32; Azure only; never secret).
	Options *apiv1.CredentialOptions `json:"options,omitempty"`
}

// CloudAccountActionIn changes an account's connection.
type CloudAccountActionIn struct {
	AccountID        string `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	Action           string `json:"action" jsonschema:"check re-validates access; disconnect blocks new provisioning; reconnect allows it again; delete removes the account"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the account is still at this revision"`
	Confirm          string `json:"confirm,omitempty"`
}

// CloudAccountPreview is an account action's reach.
type CloudAccountPreview struct {
	Account    apiv1.CloudAccount  `json:"account"`
	Dependents []apiv1.CloudServer `json:"dependents"`
}

// CloudAccountResult is the account after the action (absent when deleted).
type CloudAccountResult struct {
	Account *apiv1.CloudAccount `json:"account,omitempty"`
	Deleted bool                `json:"deleted,omitempty"`
}

// PlacementIn places new servers.
type PlacementIn struct {
	SiteID   string   `json:"site_id,omitempty" jsonschema:"site the new nodes join (site_...)"`
	GroupIDs []string `json:"group_ids,omitempty" jsonschema:"groups the new nodes join (grp_...)"`
}

// ShareAssignmentIn adds new servers to a share.
type ShareAssignmentIn struct {
	ShareID string `json:"share_id" jsonschema:"share (share_...)"`
	Role    string `json:"role" jsonschema:"read_write, receive_only or send_only"`
	Path    string `json:"path" jsonschema:"absolute folder on the new servers (/srv/... or C:\\...)"`
}

// ProvisionIn asks for cloud servers.
type ProvisionIn struct {
	AccountID   string              `json:"account_id" jsonschema:"cloud account ID (cacct_...)"`
	Region      string              `json:"region" jsonschema:"catalog region ID"`
	Image       string              `json:"image" jsonschema:"catalog image ID"`
	Size        string              `json:"size" jsonschema:"catalog size ID"`
	Network     string              `json:"network" jsonschema:"catalog network ID"`
	DiskGiB     int                 `json:"disk_gib" jsonschema:"boot disk size"`
	Quantity    int                 `json:"quantity" jsonschema:"number of servers"`
	NamePrefix  string              `json:"name_prefix,omitempty" jsonschema:"nodes are named <prefix>-<n> (default cloud)"`
	Roles       []string            `json:"roles,omitempty" jsonschema:"roles installed (default agent; never controller)"`
	MaxAttempts int                 `json:"max_attempts,omitempty" jsonschema:"attempts before the provision fails (default 3)"`
	Placement   *PlacementIn        `json:"placement,omitempty"`
	Shares      []ShareAssignmentIn `json:"shares,omitempty" jsonschema:"shares each new server joins once approved"`
	// Approval and OpenWeb (card PD2).
	Approval string `json:"approval,omitempty" jsonschema:"manual (default: nodes wait for an operator) or auto (the controller approves each node with the fingerprint it verified; delivery stays held)"`
	OpenWeb  bool   `json:"open_web,omitempty" jsonschema:"open TCP 80/443 to everyone on edge servers (ACME http-01); needs the edge role"`
	Confirm  string `json:"confirm,omitempty"`
	// ConfirmHighCost acknowledges an estimate above the controller's
	// high-cost threshold; not part of the confirmation binding.
	ConfirmHighCost bool `json:"confirm_high_cost,omitempty" jsonschema:"required (with confirm) when the estimate is above the controller's high-cost threshold; set it only after the user explicitly accepted that cost"`
}

// ProvisionPreview is what provisioning creates and costs.
type ProvisionPreview struct {
	Account  apiv1.CloudAccount          `json:"account"`
	Request  apiv1.CloudProvisionRequest `json:"request"`
	Estimate apiv1.CloudEstimate         `json:"estimate"`
}

// ProvisionsIn lists provisions.
type ProvisionsIn struct {
	AccountID string `json:"account_id,omitempty" jsonschema:"only provisions of this account"`
	Cursor    string `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// ProvisionIDIn names a provision.
type ProvisionIDIn struct {
	ProvisionID string `json:"provision_id" jsonschema:"provision ID (cprv_...)"`
}

// ProvisionActionIn acts on a provision.
type ProvisionActionIn struct {
	ProvisionID      string `json:"provision_id" jsonschema:"provision ID (cprv_...)"`
	Action           string `json:"action" jsonschema:"cancel stops it and deletes servers not yet enrolled; retry runs it again; remove_server deletes one server"`
	ServerIndex      int    `json:"server_index,omitempty" jsonschema:"1-based server index (remove_server)"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty" jsonschema:"fail unless the provision is still at this revision"`
	Confirm          string `json:"confirm,omitempty"`
}

func (m *module) cloud(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_accounts", Title: "Cloud providers and accounts", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "List cloud providers this build supports (with the names of configured credential references, never their contents) " +
			"and connected cloud accounts with status, last access check, dependent servers and active provisions, plus the controller's " +
			"provisioning readiness (the controller's egress address new servers open SSH/WinRM and their control listener to, the " +
			"packages the controller copies to them with their verify state, the managed firewall; nothing connects to the controller; " +
			"a blocking check refuses every provision) and its cloud settings (high-cost threshold, cache times)."},
		func(ctx context.Context, c *mcpserver.Call, _ struct{}) (CloudOverview, error) {
			var out CloudOverview
			var pp apiv1.CloudProviderPage
			if err := get(ctx, c, "/api/v1/cloud-providers", nil, &pp); err != nil {
				return out, err
			}
			var ap apiv1.Page[apiv1.CloudAccount]
			if err := get(ctx, c, "/api/v1/cloud-accounts", nil, &ap); err != nil {
				return out, err
			}
			out.Providers, out.Accounts, out.Readiness = orEmpty(pp.Items), orEmpty(ap.Items), pp.Readiness
			var cs apiv1.CloudSettings
			switch err := get(ctx, c, "/api/v1/cloud-settings", nil, &cs); {
			case err == nil:
				out.Settings = &cs
			case !notFound(err):
				return out, err
			}
			out.Note = "Connect an account with eridian_cloud_account_connect, naming a stored credential (store its secret first with " +
				"eridian_credential_change, which needs credentials.secret_write). Each provider's setup guide (required permissions, " +
				"ready-to-copy policy/role and CLI script) is in the console's Add account wizard."
			return out, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_account_connect", Title: "Connect a cloud account", Group: g,
		Permissions: []string{permClusterRead, permClusterEdit},
		Description: "Connect a cloud account with a credential already stored on the controller (auth_ref; store its secret first with " +
			"eridian_credential_change kind cloud.<provider>, which needs credentials.secret_write; cloud.aws, cloud.azure and cloud.gcp " +
			"take their key files, cloud.hetzner, cloud.digitalocean, cloud.vultr and cloud.linode one API token {api_token}, cloud.ovh an " +
			"OpenStack user {user_name, password, project_id, auth_url (an OVHcloud Keystone URL only)}). Returns what will be " +
			"stored and a confirmation code; call again with confirm=<code>. The controller then checks the access with the provider and " +
			"stores nothing when the check fails (details name missing permissions). Connecting creates no servers and costs nothing.",
		Schema: schemas(confirmSchema, enumOf("provider", cloudProviders()...))}, m.accountConnect)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_account", Title: "Cloud account detail", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Show one cloud account (with its allow-list settings and, for Azure accounts with console-stored credentials, the server " +
			"options: VM size allow-list, OS disk type, public IPv4), optionally with every region it sees (regions=true), the " +
			"v1 all-region catalog (catalog=true; slow on large accounts, prefer eridian_cloud_catalog) and the servers created through it that may still exist."},
		func(ctx context.Context, c *mcpserver.Call, in CloudAccountIn) (CloudAccountDetail, error) {
			if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
				return CloudAccountDetail{}, err
			}
			var out CloudAccountDetail
			p := "/api/v1/cloud-accounts/" + esc(in.AccountID)
			if err := get(ctx, c, p, nil, &out.Account); err != nil {
				return out, err
			}
			if in.Catalog {
				out.Catalog = &apiv1.CloudCatalog{}
				if err := get(ctx, c, p+"/catalog", nil, out.Catalog); err != nil {
					return CloudAccountDetail{}, err
				}
			}
			if in.Regions {
				out.Regions = &apiv1.CloudRegionList{}
				if err := get(ctx, c, p+"/catalog/regions", nil, out.Regions); err != nil {
					return CloudAccountDetail{}, err
				}
			}
			if in.Dependents {
				var dp apiv1.Page[apiv1.CloudServer]
				if err := get(ctx, c, p+"/dependents", nil, &dp); err != nil {
					return CloudAccountDetail{}, err
				}
				out.Dependents = orEmpty(dp.Items)
			}
			if hasCredentialOptions(out.Account.Provider) && out.Account.CredentialSource == apiv1.CredentialFromConsole {
				if o, err := credentialOptions(ctx, c, out.Account); err == nil {
					out.Options = &o
				}
			}
			return out, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_account_action", Title: "Check, disconnect, reconnect or delete a cloud account", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "check re-validates the account's access and reconnect allows provisioning again (both apply at once). disconnect " +
			"(blocks new provisioning; existing servers stay managed) and delete (refused while servers or provisions depend on it) return " +
			"the impact and a confirmation code first; call again with confirm=<code>.",
		Schema: schemas(confirmSchema, enumOf("action", "check", "disconnect", "reconnect", "delete"))}, m.accountAction)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_provision", Title: "Provision cloud servers", Group: g,
		Permissions: []string{permClusterEdit},
		Description: "Create cloud servers: the controller dials each new server over SSH (Linux) or WinRM (Windows) with a one-time " +
			"credential, copies an Eridian package from its own store, installs it and enrolls the node over its control listener " +
			"(nothing connects to the controller; nodes are pending with delivery held until approved, or approved at once with " +
			"approval=auto). " +
			"BILLABLE: without confirm returns the provider's monthly list-price estimate and a confirmation code and creates nothing; " +
			"present the cost to the user and call again with the same arguments and confirm=<code> only after they approve. An estimate " +
			"above the controller's high-cost threshold (impact.warnings says so) also needs confirm_high_cost=true, set only after the user " +
			"explicitly accepted that amount. The preview also lists the inbound firewall the servers get (impact.summary lines " +
			"'inbound firewall', estimate.firewall: security groups, NSG or firewall rules created or reused, ports and sources; " +
			"'open to the internet' marks 0.0.0.0/0; SSH/WinRM and the control listener open only to the controller's egress address; " +
			"estimate.firewall.host_only with a 'WEAKER FIREWALL' warning means the provider filters nothing and every rule is in the " +
			"server's own firewall, for example an OVHcloud project without room for security groups: tell the user why that is weaker). " +
			"Pick region, image and size from eridian_cloud_catalog. Budget providers (Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode, " +
			"OVHcloud) create Linux servers only; their sizes include the disk (disk_gib follows the size); a provider billing in EUR needs " +
			"a USD rate in eridian_cloud_settings currency_rates first (else the preview says so and a confirmed call fails with " +
			"currency_rate_missing; nothing is created), and the preview shows the provider's own price next to USD. A confirmed call is idempotent: repeating it returns the same provision.",
		Schema: schemas(confirmSchema, enumOf("roles", string(apiv1.RoleAgent), string(apiv1.RoleEdge), string(apiv1.RoleLookup)),
			enumOf("approval", apiv1.CloudApprovalManual, apiv1.CloudApprovalAuto), shareRoleEnum)}, m.provision)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_provisions", Title: "List cloud provisions", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true, Schema: mcpserver.PageSchema,
		Description: "List provisioning requests (newest state, servers, estimate, errors), optionally of one account. Paginated."},
		func(ctx context.Context, c *mcpserver.Call, in ProvisionsIn) (mcpserver.Page[apiv1.CloudProvision], error) {
			q := url.Values{}
			if in.AccountID != "" {
				if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
					return mcpserver.Page[apiv1.CloudProvision]{}, err
				}
				q.Set("account_id", in.AccountID)
			}
			return mcpserver.ListControllerPage[apiv1.CloudProvision](ctx, c.Controller, "/api/v1/cloud-provisions", q, in.Cursor, in.Limit)
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_provision_status", Title: "Cloud provision detail", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Show one provision: state and step, attempts, each server's state, node ID and fingerprint (confirm it when " +
			"approving the node), the inbound firewall reviewed at creation (firewall: rules created or reused, ports, sources), " +
			"cleanup progress and errors."},
		func(ctx context.Context, c *mcpserver.Call, in ProvisionIDIn) (apiv1.CloudProvision, error) {
			if err := validID(in.ProvisionID, apiv1.PrefixCloudProvision, "provision_id"); err != nil {
				return apiv1.CloudProvision{}, err
			}
			var p apiv1.CloudProvision
			err := get(ctx, c, "/api/v1/cloud-provisions/"+esc(in.ProvisionID), nil, &p)
			return p, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_provision_action", Title: "Cancel, retry or trim a provision", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "cancel a provision (deletes servers that are not kept), retry a failed one (creates servers again: billable), or " +
			"remove one server (remove_server deletes it at the provider). Returns the impact and a confirmation code first; call again " +
			"with confirm=<code>.",
		Schema: schemas(confirmSchema, enumOf("action", "cancel", "retry", "remove_server"))}, m.provisionAction)
	m.cloudCatalog(r)
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_cloud_account_options", Title: "Cloud account server options", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Show or change the server options kept in an Azure account's stored credential: disk_sku (Premium_LRS, " +
			"StandardSSD_LRS, Standard_LRS), public_ip and ssh_public_key (public key only); locations and vm_sizes only as [] to clear a " +
			"legacy list (every location is offered; location and size allow-lists are allowed_regions and allowed_sizes in " +
			"eridian_cloud_account_settings). " +
			"The client secret is never read or sent and is kept as stored. With no option fields, returns the current options without " +
			"changing anything; with fields, returns the change and a confirmation code first; call again with confirm=<code>. Applies to " +
			"servers provisioned afterwards; accounts sharing the credential get the change too.",
		Schema: schemas(confirmSchema, enumOf("disk_sku", apiv1.AzureDiskSKUs...))}, m.cloudAccountOptions)
}

// cloudProviders are the providers accounts can be connected for: the
// registry's built providers (v49; an unfinished adapter is never
// offered); tests also use the fake one.
func cloudProviders() []string {
	var out []string
	for _, p := range apiv1.OfferedCloudProviders(true) {
		out = append(out, string(p))
	}
	return out
}

func (m *module) accountConnect(ctx context.Context, c *mcpserver.Call, in CloudAccountConnectIn) (Change[CloudConnectPreview, apiv1.CloudAccount], error) {
	type out = Change[CloudConnectPreview, apiv1.CloudAccount]
	// The API calls auth_ref credential_ref.
	arg := func(err error) error {
		var e *apiv1.Error
		if errors.As(err, &e) && e.Field == "credential_ref" {
			return e.WithField("auth_ref")
		}
		return err
	}
	req := apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudProvider(in.Provider), Name: in.Name,
		CredentialRef: in.AuthRef}
	if err := req.Validate(); err != nil {
		return out{}, arg(err)
	}
	pv := CloudConnectPreview{Provider: in.Provider, Name: in.Name, AuthRef: in.AuthRef, Existing: []apiv1.CloudAccount{}}
	var pp apiv1.CloudProviderPage
	if err := get(ctx, c, "/api/v1/cloud-providers", nil, &pp); err != nil {
		return out{}, err
	}
	i := slices.IndexFunc(pp.Items, func(p apiv1.CloudProviderInfo) bool { return p.Provider == req.Provider })
	if i < 0 || !pp.Items[i].Available {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "this controller has no adapter for provider %s", in.Provider).WithField("provider")
	}
	var ap apiv1.Page[apiv1.CloudAccount]
	if err := get(ctx, c, "/api/v1/cloud-accounts", nil, &ap); err != nil {
		return out{}, err
	}
	imp := Impact{Action: "connect " + in.Provider + " account " + in.Name + " with credential " + in.AuthRef,
		Summary: []string{"the controller checks the access with the provider first; nothing is stored when the check fails",
			"servers can then be provisioned through the account (each provision shows its cost and needs its own approval)"}}
	for _, a := range ap.Items {
		if a.Provider != req.Provider {
			continue
		}
		if strings.EqualFold(a.Name, in.Name) {
			return out{}, apiv1.Errorf(apiv1.CodeAlreadyExists, "a %s account named %q already exists: %s", a.Provider, a.Name, a.ID).
				WithField("name").WithDetail("account_id", a.ID)
		}
		if a.CredentialRef == in.AuthRef {
			imp.Warnings = append(imp.Warnings, "account "+a.ID+" ("+a.Name+") already uses this credential")
		}
		pv.Existing = append(pv.Existing, a)
	}
	return run(ctx, m, c, in.Confirm, plan[CloudConnectPreview, apiv1.CloudAccount]{impact: imp, preview: pv, bind: req,
		apply: func(ctx context.Context, _ string) (apiv1.CloudAccount, error) {
			var a apiv1.CloudAccount
			err := post(ctx, c, "/api/v1/cloud-accounts", 0, req, &a)
			return a, arg(err)
		}})
}

func usd(micros int64) string { return fmt.Sprintf("$%.2f", float64(micros)/1e6) }

func (m *module) accountAction(ctx context.Context, c *mcpserver.Call, in CloudAccountActionIn) (Change[CloudAccountPreview, CloudAccountResult], error) {
	type out = Change[CloudAccountPreview, CloudAccountResult]
	if err := validID(in.AccountID, apiv1.PrefixCloudAccount, "account_id"); err != nil {
		return out{}, err
	}
	p := "/api/v1/cloud-accounts/" + esc(in.AccountID)
	var pv CloudAccountPreview
	if err := get(ctx, c, p, nil, &pv.Account); err != nil {
		return out{}, err
	}
	a := pv.Account
	if err := expect(apiv1.ResourceCloudAccount, a.ID, in.ExpectedRevision, a.Revision); err != nil {
		return out{}, err
	}
	var dp apiv1.Page[apiv1.CloudServer]
	if err := get(ctx, c, p+"/dependents", nil, &dp); err != nil {
		return out{}, err
	}
	pv.Dependents = orEmpty(dp.Items)
	imp := Impact{Action: in.Action + " cloud account " + a.ID + " (" + a.Name + ", " + string(a.Provider) + ")",
		Summary: []string{fmt.Sprintf("status %s; %d dependent servers; %d active provisions", a.Status, a.DependentServers, a.ActiveProvisions)}}
	direct := false
	switch in.Action {
	case "check":
		direct = true
		imp.Summary = append(imp.Summary, "re-validates the credentials with the provider; a failed check blocks provisioning")
	case "reconnect":
		direct = true
		imp.Summary = append(imp.Summary, "re-validates access and allows new provisioning through the account")
	case "disconnect":
		imp.Disruptive = true
		imp.Summary = append(imp.Summary, "blocks new provisioning and retries through the account; existing servers keep running and stay managed (cleanup still uses the credentials)")
		if a.ActiveProvisions > 0 {
			imp.Warnings = append(imp.Warnings, "active provisions cannot create further servers")
		}
	case "delete":
		imp.Disruptive = true
		imp.Summary = append(imp.Summary, "removes the account reference (the credential reference in the controller configuration stays)")
		if a.DependentServers > 0 || a.ActiveProvisions > 0 || len(pv.Dependents) > 0 {
			return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cloud account %s still has %d dependent servers and %d active provisions; remove or cancel them first",
				a.ID, max(a.DependentServers, len(pv.Dependents)), a.ActiveProvisions).WithField("account_id").WithDetail("reason", "has_dependents")
		}
	default:
		return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", in.Action).WithField("action")
	}
	return run(ctx, m, c, in.Confirm, plan[CloudAccountPreview, CloudAccountResult]{impact: imp, preview: pv, direct: direct,
		bind: []any{a.ID, a.Revision, in.Action, len(pv.Dependents)},
		apply: func(ctx context.Context, _ string) (CloudAccountResult, error) {
			if in.Action == "delete" {
				if err := send(ctx, c, http.MethodDelete, p, a.Revision, nil, nil); err != nil {
					return CloudAccountResult{}, err
				}
				return CloudAccountResult{Deleted: true}, nil
			}
			rev := a.Revision
			if in.Action == "check" && in.ExpectedRevision == 0 {
				rev = 0 // a check may run on whatever revision is current
			}
			var res apiv1.CloudAccount
			if err := post(ctx, c, p+"/"+in.Action, rev, nil, &res); err != nil {
				return CloudAccountResult{}, err
			}
			return CloudAccountResult{Account: &res}, nil
		}})
}

func (in *ProvisionIn) request() apiv1.CloudProvisionRequest {
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: in.AccountID, Region: in.Region, Image: in.Image,
		Size: in.Size, Network: in.Network, DiskGiB: in.DiskGiB, Quantity: in.Quantity, NamePrefix: in.NamePrefix, MaxAttempts: in.MaxAttempts,
		Approval: in.Approval, OpenWeb: in.OpenWeb}
	for _, r := range in.Roles {
		req.Roles = append(req.Roles, apiv1.Role(r))
	}
	if in.Placement != nil {
		req.Placement = &apiv1.CloudPlacement{SiteID: in.Placement.SiteID, GroupIDs: in.Placement.GroupIDs}
	}
	for _, s := range in.Shares {
		req.Shares = append(req.Shares, apiv1.CloudShareAssignment{ShareID: s.ShareID, Role: apiv1.ShareRole(s.Role), Path: s.Path})
	}
	return req
}

func (m *module) provision(ctx context.Context, c *mcpserver.Call, in ProvisionIn) (Change[ProvisionPreview, apiv1.CloudProvision], error) {
	type out = Change[ProvisionPreview, apiv1.CloudProvision]
	req := in.request()
	if err := req.Validate(); err != nil {
		return out{}, err
	}
	var pv ProvisionPreview
	if err := get(ctx, c, "/api/v1/cloud-accounts/"+esc(req.AccountID), nil, &pv.Account); err != nil {
		return out{}, err
	}
	if pv.Account.Status != apiv1.CloudConnected {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cloud account %s is %s; provisioning needs a connected account (run check or reconnect)",
			pv.Account.ID, pv.Account.Status).WithField("account_id").WithDetail("reason", "account_not_connected")
	}
	if err := post(ctx, c, "/api/v1/cloud-provisions/estimate", 0, req, &pv.Estimate); err != nil {
		return out{}, err
	}
	pv.Request = req
	e := pv.Estimate
	roles := req.ServerRoles()
	rs := make([]string, len(roles))
	for i, r := range roles {
		rs[i] = string(r)
	}
	approval := "servers enroll pending with delivery held; nothing replicates or serves until an operator approves each node"
	if req.Approval == apiv1.CloudApprovalAuto {
		approval = "the controller approves each node automatically with the fingerprint it verified: it joins the cluster and its shares " +
			"replicate at once, with delivery held (nothing is served until it is released)"
	}
	imp := Impact{Action: fmt.Sprintf("create %d %s server(s) in %s through %s (%s)", req.Quantity, req.Size, req.Region, pv.Account.Name, pv.Account.Provider),
		Disruptive: false, Billable: true,
		Summary: []string{
			fmt.Sprintf("estimated %s per month in total (%s per server: compute %s + disk %s), list price excluding traffic and taxes",
				usd(e.MonthlyUSDMicros), usd(e.PerServerUSDMicros), usd(e.ComputeUSDMicros), usd(e.DiskUSDMicros)),
			fmt.Sprintf("image %s, %d GiB disk, network %s, roles %s, nodes named %s-<n>", req.Image, req.DiskGiB, req.Network, strings.Join(rs, ","), req.Prefix()),
			approval,
		}}
	// v49: the provider's own currency and rate, an included disk and
	// included traffic.
	if e.NativeCurrency != "" {
		rate := "no USD rate set (cloud settings currency_rates): cannot provision yet"
		if !e.CurrencyRateMissing {
			rate = "converted at " + e.CurrencyRate + " USD per " + e.NativeCurrency
		}
		imp.Summary = append(imp.Summary, fmt.Sprintf("provider price %.2f %s per month in total (%s)", float64(e.MonthlyNativeMicros)/1e6, e.NativeCurrency, rate))
	}
	if e.DiskIncluded {
		imp.Summary = append(imp.Summary, fmt.Sprintf("the size includes its %d GiB disk (disk_gib follows the size)", e.DiskGiB))
	}
	if e.IncludedTrafficBytes != nil {
		imp.Summary = append(imp.Summary, fmt.Sprintf("includes %.1f TiB of traffic per server per month", float64(*e.IncludedTrafficBytes)/(1<<40)))
	}
	// The inbound firewall the servers get (card CS7): ports opened and to
	// which sources, before anything is paid for.
	imp.Summary = append(imp.Summary, firewallLines(e.Firewall)...)
	if e.Firewall != nil && e.Firewall.Note != "" {
		imp.Warnings = append(imp.Warnings, "inbound firewall: "+e.Firewall.Note)
	}
	// Card B11: the provider filters nothing; the user must hear why the
	// server's own firewall is weaker before confirming.
	if e.Firewall != nil && e.Firewall.HostOnly {
		imp.Warnings = append(imp.Warnings, "WEAKER FIREWALL: the provider filters nothing for these servers; every rule is in the server's own firewall. "+e.Firewall.Warning)
	}
	if e.Note != "" {
		imp.Warnings = append(imp.Warnings, e.Note)
	}
	if e.HighCost {
		msg := fmt.Sprintf("HIGH COST: the estimate is above the controller's high-cost threshold of %s per month", usd(e.HighCostThresholdUSDMicros))
		if !in.ConfirmHighCost {
			msg += "; after the user explicitly accepts this amount call again with confirm=<code> and confirm_high_cost=true"
		}
		imp.Warnings = append(imp.Warnings, msg)
	}
	for _, w := range e.Warnings {
		imp.Warnings = append(imp.Warnings, w.Message)
	}
	return run(ctx, m, c, in.Confirm, plan[ProvisionPreview, apiv1.CloudProvision]{impact: imp, preview: pv,
		bind: []any{req, e.MonthlyUSDMicros, e.Currency, e.CurrencyRate},
		apply: func(ctx context.Context, code string) (apiv1.CloudProvision, error) {
			r := req
			r.ConfirmMonthlyUSDMicros, r.ConfirmHighCost, r.ConfirmCurrencyRate = e.MonthlyUSDMicros, in.ConfirmHighCost, e.CurrencyRate
			r.IdempotencyKey = idempotencyKey(code)
			var p apiv1.CloudProvision
			err := post(ctx, c, "/api/v1/cloud-provisions", 0, r, &p)
			return p, err
		}})
}

func (m *module) provisionAction(ctx context.Context, c *mcpserver.Call, in ProvisionActionIn) (Change[apiv1.CloudProvision, apiv1.CloudProvision], error) {
	type out = Change[apiv1.CloudProvision, apiv1.CloudProvision]
	if err := validID(in.ProvisionID, apiv1.PrefixCloudProvision, "provision_id"); err != nil {
		return out{}, err
	}
	p := "/api/v1/cloud-provisions/" + esc(in.ProvisionID)
	var pr apiv1.CloudProvision
	if err := get(ctx, c, p, nil, &pr); err != nil {
		return out{}, err
	}
	if err := expect(apiv1.ResourceCloudProvision, pr.ID, in.ExpectedRevision, pr.Revision); err != nil {
		return out{}, err
	}
	if in.Action != "remove_server" && in.ServerIndex != 0 {
		return out{}, apiv1.NewError(apiv1.CodeInvalidArgument, "server_index applies to remove_server only").WithField("server_index")
	}
	live := 0
	for _, s := range pr.Servers {
		if s.State.MayExist() {
			live++
		}
	}
	imp := Impact{Action: in.Action + " provision " + pr.ID, Disruptive: true,
		Summary: []string{fmt.Sprintf("state %s; %d of %d servers may exist at the provider; estimate %s per month",
			pr.State, live, pr.Quantity, usd(pr.Estimate.MonthlyUSDMicros))}}
	path := p + "/" + in.Action
	switch in.Action {
	case "cancel":
		imp.Summary = append(imp.Summary, "stops the provision; servers not yet enrolled are deleted at the provider, enrolled ones stay as pending nodes")
	case "retry":
		imp.Billable = true
		imp.Summary = append(imp.Summary, "runs the provision again: failed servers are created again and billed (up to "+usd(pr.Estimate.MonthlyUSDMicros)+" per month in total)")
	case "remove_server":
		if in.ServerIndex < 1 || in.ServerIndex > len(pr.Servers) {
			return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "server_index must be 1-%d", len(pr.Servers)).WithField("server_index")
		}
		s := pr.Servers[in.ServerIndex-1]
		imp.Summary = append(imp.Summary, fmt.Sprintf("deletes server %d (%s, %s, instance %s) at the provider", s.Index, s.Name, s.State, orNone(s.InstanceID)))
		if s.NodeID != "" {
			imp.Warnings = append(imp.Warnings, "node "+s.NodeID+" enrolled from this server goes offline")
		}
		path = fmt.Sprintf("%s/servers/%d/remove", p, in.ServerIndex)
	default:
		return out{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", in.Action).WithField("action")
	}
	return run(ctx, m, c, in.Confirm, plan[apiv1.CloudProvision, apiv1.CloudProvision]{impact: imp, preview: pr,
		bind: []any{pr.ID, pr.Revision, in.Action, in.ServerIndex},
		apply: func(ctx context.Context, _ string) (apiv1.CloudProvision, error) {
			var res apiv1.CloudProvision
			err := post(ctx, c, path, pr.Revision, nil, &res)
			return res, err
		}})
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// shareRoleEnum lists the share roles of provision share assignments.
func shareRoleEnum(in *jsonschema.Schema) {
	s := in.Properties["shares"]
	if s == nil || s.Items == nil || s.Items.Properties["role"] == nil {
		panic("mcpdelivery: provision input has no shares[].role")
	}
	s.Items.Properties["role"].Enum = []any{string(apiv1.ShareReadWrite), string(apiv1.ShareReceiveOnly), string(apiv1.ShareSendOnly)}
}

// firewallLines describes an inbound firewall plan (card CS7), one line
// per rule: "inbound firewall: create security_group eridian-nodes-agent
// (vpc vpc-0abc): tcp 7401 from 0.0.0.0/0, ::/0 (open to the internet)".
func firewallLines(fw *apiv1.CloudFirewallPlan) []string {
	if fw == nil {
		return []string{"inbound firewall: not reported by this provider's adapter"}
	}
	if len(fw.Entries) == 0 {
		return []string{"inbound firewall: no rules are created"}
	}
	var out []string
	for _, e := range fw.Entries {
		name := e.Name
		if e.Rule != "" {
			name += " rule " + e.Rule
		}
		if e.Scope != "" {
			name += " (" + e.Scope + ")"
		}
		ports := make([]string, len(e.Ports))
		for i, p := range e.Ports {
			ports[i] = fmt.Sprint(p)
		}
		line := fmt.Sprintf("inbound firewall: %s %s %s: %s %s from %s", e.Action, e.Kind, name, e.Protocol,
			strings.Join(ports, ","), strings.Join(e.Sources, ", "))
		if e.Public {
			line += " (open to the internet)"
		}
		if e.Purpose == apiv1.FirewallPurposeController {
			line += " (the controller's egress address only: SSH/WinRM and the node control listener)"
		}
		if e.Note != "" {
			line += "; " + e.Note
		}
		out = append(out, line)
	}
	switch fw.Lifetime {
	case apiv1.FirewallKept:
		out = append(out, "inbound firewall rules are shared and kept when the servers are deleted")
	case apiv1.FirewallDeletedWithServer:
		out = append(out, "inbound firewall rules are per server and deleted with it")
	}
	return out
}
