package v1

import (
	"testing"
	"time"
)

func sampleCloudAccount() *CloudAccount {
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	return &CloudAccount{Schema: SchemaCloudAccount, ID: "cacct_0123456789abcdefghjkmnpqr0", Revision: 3, Provider: CloudAWS,
		Name: "Eridian Sandbox", CredentialRef: "aws-sandbox", Status: CloudConnected,
		LastCheck:        &CloudAccessCheck{CheckedAt: at, OK: true, ProviderAccount: "123456789012"},
		DependentServers: 2, ActiveProvisions: 1, CreatedBy: "usr_0123456789abcdefghjkmnpqr0", CreatedAt: at, UpdatedAt: at}
}

func sampleCloudProvision() *CloudProvision {
	at := time.Date(2026, 12, 18, 9, 31, 0, 0, time.UTC)
	est := CloudEstimate{Schema: SchemaCloudEstimate, AccountID: "cacct_0123456789abcdefghjkmnpqr0", Provider: CloudAWS, Currency: "USD",
		Quantity: 2, ComputeUSDMicros: 32_000_000, DiskUSDMicros: 10_240_000, PerServerUSDMicros: 42_240_000, MonthlyUSDMicros: 84_480_000,
		Note: "list prices per month, excluding traffic, taxes and discounts"}
	return &CloudProvision{Schema: SchemaCloudProvision, ID: "cprv_0123456789abcdefghjkmnpqr0", Revision: 9,
		AccountID: "cacct_0123456789abcdefghjkmnpqr0", Provider: CloudAWS, Region: "us-west-1", Image: "ami-0abc", Size: "t3.medium",
		Network: "vpc-edge", DiskGiB: 128, Quantity: 2, NamePrefix: "sfo-cloud", Roles: []Role{RoleAgent, RoleEdge}, Estimate: est,
		Placement: &CloudPlacement{SiteID: "site_0123456789abcdefghjkmnpqr0", GroupIDs: []string{"grp_0123456789abcdefghjkmnpqr0"}},
		Shares:    []CloudShareAssignment{{ShareID: "share_0123456789abcdefghjkmnpqr0", Role: ShareReceiveOnly, Path: "/srv/web-assets"}},
		State:     CloudRunning, Step: "attempt 1 of 3", Attempts: 1, MaxAttempts: 3, JobID: "job_0123456789abcdefghjkmnpqr0",
		Servers: []CloudServer{
			{Index: 1, Name: "sfo-cloud-01", State: CloudServerEnrolled, InstanceID: "i-0a1", Address: "198.51.100.7",
				InvitationID: "inv_0123456789abcdefghjkmnpqr0", BootStartedAt: &at, NodeID: "node_0123456789abcdefghjkmnpqr0",
				Fingerprint: "sha256:" + "ab" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd",
				Membership:  MembershipPending, Delivery: DeliveryHeld, Setup: "applied"},
			{Index: 2, Name: "sfo-cloud-02", State: CloudServerBooting, InstanceID: "i-0a2", Generation: 1,
				InvitationID: "inv_1123456789abcdefghjkmnpqr0", BootStartedAt: &at},
		},
		IdempotencyKey: "console-7f3a", CreatedBy: "usr_0123456789abcdefghjkmnpqr0", CreatedAt: at, UpdatedAt: at}
}

func TestCloudGoldens(t *testing.T) {
	checkGolden(t, "cloud_account.json", SchemaCloudAccount, sampleCloudAccount(), func() any { return &CloudAccount{} })
	checkGolden(t, "cloud_provision.json", SchemaCloudProvision, sampleCloudProvision(), func() any { return &CloudProvision{} })
}

func TestCloudValidation(t *testing.T) {
	for name, mut := range map[string]func(a *CloudAccount){
		"provider":     func(a *CloudAccount) { a.Provider = "AWS!" },
		"name":         func(a *CloudAccount) { a.Name = " padded" },
		"ref":          func(a *CloudAccount) { a.CredentialRef = "../etc/shadow" },
		"status":       func(a *CloudAccount) { a.Status = "maybe" },
		"disconnected": func(a *CloudAccount) { a.Status = CloudDisconnected },
	} {
		a := sampleCloudAccount()
		mut(a)
		if err := a.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("account %s: %v", name, err)
		}
	}
	good := CloudProvisionRequest{Schema: SchemaCloudProvisionRequest, AccountID: "cacct_0123456789abcdefghjkmnpqr0",
		Region: "us-west-1", Image: "ami-1", Size: "t3.medium", Network: "vpc-1", DiskGiB: 64, Quantity: 1}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	if good.Attempts() != DefaultCloudAttempts || good.Prefix() != "cloud" || len(good.ServerRoles()) != 1 {
		t.Fatal("defaults")
	}
	for field, mut := range map[string]func(r *CloudProvisionRequest){
		"account_id": func(r *CloudProvisionRequest) { r.AccountID = "node_0123456789abcdefghjkmnpqr0" },
		"image":      func(r *CloudProvisionRequest) { r.Image = "has space" },
		"disk_gib":   func(r *CloudProvisionRequest) { r.DiskGiB = 0 },
		"quantity":   func(r *CloudProvisionRequest) { r.Quantity = MaxCloudQuantity + 1 },
		"placement.site_id": func(r *CloudProvisionRequest) {
			r.Placement = &CloudPlacement{SiteID: "grp_0123456789abcdefghjkmnpqr0"}
		},
		"placement.group_ids[1]": func(r *CloudProvisionRequest) {
			r.Placement = &CloudPlacement{GroupIDs: []string{"grp_0123456789abcdefghjkmnpqr0", "grp_0123456789abcdefghjkmnpqr0"}}
		},
		"shares[0].share_id": func(r *CloudProvisionRequest) {
			r.Shares = []CloudShareAssignment{{ShareID: "x", Role: ShareReadWrite, Path: "/srv"}}
		},
		"shares[1].share_id": func(r *CloudProvisionRequest) {
			s := CloudShareAssignment{ShareID: "share_0123456789abcdefghjkmnpqr0", Role: ShareReadWrite, Path: "/srv"}
			r.Shares = []CloudShareAssignment{s, s}
		},
		"shares[0].role": func(r *CloudProvisionRequest) {
			r.Shares = []CloudShareAssignment{{ShareID: "share_0123456789abcdefghjkmnpqr0", Role: "owner", Path: "/srv"}}
		},
		"shares[0].path": func(r *CloudProvisionRequest) {
			r.Shares = []CloudShareAssignment{{ShareID: "share_0123456789abcdefghjkmnpqr0", Role: ShareReadWrite, Path: "srv/relative"}}
		},
		"name_prefix":                func(r *CloudProvisionRequest) { r.NamePrefix = "Bad_Prefix" },
		"roles":                      func(r *CloudProvisionRequest) { r.Roles = []Role{RoleController} },
		"idempotency_key":            func(r *CloudProvisionRequest) { r.IdempotencyKey = "has space" },
		"confirm_monthly_usd_micros": func(r *CloudProvisionRequest) { r.ConfirmMonthlyUSDMicros = -1 },
		"max_attempts":               func(r *CloudProvisionRequest) { r.MaxAttempts = MaxCloudAttempts + 1 },
	} {
		r := good
		mut(&r)
		if err := r.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != field {
			t.Errorf("request %s: %v", field, err)
		}
	}
	win := good
	win.Placement = &CloudPlacement{SiteID: "site_0123456789abcdefghjkmnpqr0"}
	win.Shares = []CloudShareAssignment{{ShareID: "share_0123456789abcdefghjkmnpqr0", Role: ShareSendOnly, Path: `D:\content`}}
	if err := win.Validate(); err != nil || win.Placement.Empty() || !(*CloudPlacement)(nil).Empty() {
		t.Errorf("windows path / placement: %v", err)
	}
	p := sampleCloudProvision()
	p.Servers = p.Servers[:1]
	if err := p.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Errorf("server count: %v", err)
	}
	if !CloudServerBooting.MayExist() || CloudServerDeleted.MayExist() || CloudServerPending.MayExist() {
		t.Error("MayExist")
	}
	if !CloudAwaitingApproval.Terminal() || CloudRunning.Terminal() {
		t.Error("Terminal")
	}
}

func TestCloudDiskPrice(t *testing.T) {
	flat := CloudDisk{MonthlyUSDMicrosPerGiB: 80_000}
	if v, ok := flat.MonthlyUSDMicros(40); !ok || v != 3_200_000 {
		t.Fatalf("per GiB: %d %v", v, ok)
	}
	tiered := CloudDisk{MonthlyUSDMicrosPerGiB: 999, Tiers: []CloudDiskTier{
		{Name: "P4", MaxGiB: 32, MonthlyUSDMicros: 5_280_000}, {Name: "P6", MaxGiB: 64, MonthlyUSDMicros: 10_210_000}}}
	for gib, want := range map[int]int64{30: 5_280_000, 32: 5_280_000, 33: 10_210_000, 64: 10_210_000} {
		if v, ok := tiered.MonthlyUSDMicros(gib); !ok || v != want {
			t.Fatalf("%d GiB: %d %v, want %d", gib, v, ok, want)
		}
	}
	if _, ok := tiered.MonthlyUSDMicros(65); ok {
		t.Fatal("65 GiB fits no tier")
	}
}
