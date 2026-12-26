package cloud

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

func decodeProvision(res store.Resource) (apiv1.CloudProvision, error) {
	var p apiv1.CloudProvision
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return p, apiv1.Wrap(apiv1.CodeInternal, err, "decode cloud provision")
	}
	p.Revision = res.Revision
	return p, nil
}

func provisionDoc(p apiv1.CloudProvision) json.RawMessage {
	p.Revision = 0
	for i := range p.Servers {
		p.Servers[i].Membership, p.Servers[i].Delivery = "", ""
		if p.Servers[i].State == apiv1.CloudServerApproved || p.Servers[i].State == apiv1.CloudServerRejected {
			p.Servers[i].State = apiv1.CloudServerEnrolled // derived states are never stored
		}
	}
	if p.State == apiv1.CloudCompleted {
		p.State = apiv1.CloudAwaitingApproval
	}
	return mustJSON(p)
}

func readNode(r *store.ReadTx, id string) (apiv1.NodeIdentity, bool) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, false
	}
	var n apiv1.NodeIdentity
	return n, json.Unmarshal(res.Data, &n) == nil
}

// present derives server and provision states from the enrolled nodes:
// approved when the operator approved the node, rejected when it was
// revoked or decommissioned, completed once every enrolled server is
// approved.
func present(r *store.ReadTx, p apiv1.CloudProvision) apiv1.CloudProvision {
	p.Servers = append([]apiv1.CloudServer(nil), p.Servers...)
	enrolled, approved := 0, 0
	for i := range p.Servers {
		sv := &p.Servers[i]
		if sv.NodeID == "" {
			continue
		}
		n, ok := readNode(r, sv.NodeID)
		if !ok {
			continue
		}
		sv.Membership, sv.Delivery = n.Membership, n.Delivery
		if sv.State != apiv1.CloudServerEnrolled {
			continue
		}
		enrolled++
		switch n.Membership {
		case apiv1.MembershipApproved:
			sv.State = apiv1.CloudServerApproved
			approved++
		case apiv1.MembershipRevoked, apiv1.MembershipDecommissioned:
			sv.State = apiv1.CloudServerRejected
		}
	}
	if p.State == apiv1.CloudAwaitingApproval && enrolled > 0 && approved == enrolled {
		p.State, p.Step = apiv1.CloudCompleted, "every server approved"
	}
	return p
}

// ---- cost review ----

func findOption(list []apiv1.CloudOption, id string) (apiv1.CloudOption, bool) {
	for _, o := range list {
		if o.ID == id {
			return o, true
		}
	}
	return apiv1.CloudOption{}, false
}

// estimate checks the request against the account's catalog and prices it.
func estimate(a apiv1.CloudAccount, c apiv1.CloudCatalog, req apiv1.CloudProvisionRequest) (apiv1.CloudEstimate, error) {
	inv := func(field, format string, args ...any) error {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, format, args...).WithField(field)
	}
	regionOK := false
	for _, r := range c.Regions {
		regionOK = regionOK || r.ID == req.Region
	}
	if !regionOK {
		return apiv1.CloudEstimate{}, inv("region", "region %q is not offered by this account", req.Region)
	}
	img, ok := findOption(c.Images, req.Image)
	if !ok || !img.AvailableIn(req.Region) {
		return apiv1.CloudEstimate{}, inv("image", "image %q is not available in %s", req.Image, req.Region)
	}
	if net, ok := findOption(c.Networks, req.Network); !ok || !net.AvailableIn(req.Region) {
		return apiv1.CloudEstimate{}, inv("network", "network %q is not available in %s", req.Network, req.Region)
	}
	var size *apiv1.CloudSize
	for i := range c.Sizes {
		if c.Sizes[i].ID == req.Size {
			size = &c.Sizes[i]
		}
	}
	if size == nil || !size.AvailableIn(req.Region) {
		return apiv1.CloudEstimate{}, inv("size", "size %q is not available in %s", req.Size, req.Region)
	}
	if img.Arch != "" && size.Arch != "" && img.Arch != size.Arch {
		return apiv1.CloudEstimate{}, inv("image", "image %q is %s but size %q is %s", img.ID, img.Arch, size.ID, size.Arch)
	}
	if size.OS != "" && img.OS != size.OS {
		return apiv1.CloudEstimate{}, inv("size", "size %q is priced for %s images but image %q runs %s", size.ID, size.OS, img.ID, cmp.Or(img.OS, "an unknown OS"))
	}
	if img.OS != "" && img.OS != "linux" && img.OS != "windows" {
		return apiv1.CloudEstimate{}, inv("image", "image %q runs %s; Eridian nodes run on linux or windows", img.ID, img.OS)
	}
	if spec, ok := apiv1.CloudProviderSpecOf(a.Provider); ok && img.OS == "windows" && !spec.Caps.Windows {
		return apiv1.CloudEstimate{}, inv("image", "%s provisions Linux servers only; image %q runs windows", spec.Label, img.ID)
	}
	e := apiv1.CloudEstimate{Schema: apiv1.SchemaCloudEstimate, AccountID: a.ID, Provider: a.Provider, Currency: c.Currency,
		Quantity: req.Quantity, Note: "list prices per month, excluding traffic, taxes and discounts"}
	// v49: a size whose plan includes its disk sets disk_gib itself and
	// adds no disk cost.
	var disk, diskNative int64
	if size.IncludedDiskGiB > 0 {
		e.DiskGiB, e.DiskIncluded = size.IncludedDiskGiB, true
	} else {
		if req.DiskGiB < c.Disk.MinGiB || (c.Disk.MaxGiB > 0 && req.DiskGiB > c.Disk.MaxGiB) {
			return apiv1.CloudEstimate{}, inv("disk_gib", "disk_gib must be %d-%d for %s", c.Disk.MinGiB, c.Disk.MaxGiB, c.Disk.Type)
		}
		var ok bool
		if disk, ok = c.Disk.MonthlyUSDMicros(req.DiskGiB); !ok {
			return apiv1.CloudEstimate{}, inv("disk_gib", "no %s tier holds %d GiB", c.Disk.Type, req.DiskGiB)
		}
		diskNative, _ = c.Disk.MonthlyNativeMicros(req.DiskGiB)
	}
	if size.IncludedTrafficBytes != nil {
		t := *size.IncludedTrafficBytes
		e.IncludedTrafficBytes = &t
		e.Note = "list prices per month, excluding traffic beyond what the size includes, taxes and discounts"
	}
	if c.NativeCurrency != "" {
		e.NativeCurrency, e.CurrencyRate, e.CurrencyRateMissing = c.NativeCurrency, c.CurrencyRate, c.CurrencyRateMissing
		e.ComputeNativeMicros, e.DiskNativeMicros = size.MonthlyNativeMicros, diskNative
		e.PerServerNativeMicros = e.ComputeNativeMicros + e.DiskNativeMicros
		e.MonthlyNativeMicros = e.PerServerNativeMicros * int64(req.Quantity)
	}
	if !e.CurrencyRateMissing {
		e.ComputeUSDMicros, e.DiskUSDMicros = size.MonthlyUSDMicros, disk
		e.PerServerUSDMicros = e.ComputeUSDMicros + e.DiskUSDMicros
		e.MonthlyUSDMicros = e.PerServerUSDMicros * int64(req.Quantity)
	}
	return e, nil
}

func requireConnected(a apiv1.CloudAccount) error {
	switch a.Status {
	case apiv1.CloudConnected:
		return nil
	case apiv1.CloudDisconnected:
		return precondition("account_disconnected", "account %s is disconnected; reconnect it to provision", a.Name).WithField("account_id")
	default:
		return precondition("account_error", "account %s failed its last access check; check it again before provisioning", a.Name).WithField("account_id")
	}
}

// Estimate prices a request without writing anything. It refuses what
// CreateProvision would refuse about the request itself (an image that
// needs a package the controller does not have, a size whose price is
// not known yet) and carries warnings that do not block (an unknown
// egress address, a network without public addresses). It reads the
// per-region v2 catalog (card CS6), so typed image references are
// resolved through the provider.
func (s *Service) Estimate(ctx context.Context, req apiv1.CloudProvisionRequest) (apiv1.CloudEstimate, error) {
	if err := req.Validate(); err != nil {
		return apiv1.CloudEstimate{}, err
	}
	a, err := s.GetAccount(ctx, req.AccountID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.CloudEstimate{}, apiv1.Errorf(apiv1.CodeNotFound, "cloud account %s not found", req.AccountID).WithField("account_id")
	}
	if err != nil {
		return apiv1.CloudEstimate{}, err
	}
	if err := requireConnected(a); err != nil {
		return apiv1.CloudEstimate{}, err
	}
	ss, err := s.open(ctx, a)
	if err != nil {
		return apiv1.CloudEstimate{}, err
	}
	c, err := s.selection(ctx, ss, req)
	if err != nil {
		return apiv1.CloudEstimate{}, err
	}
	e, err := estimate(a, c, req)
	if err != nil {
		return apiv1.CloudEstimate{}, err
	}
	if err := s.checkPackage(c, req); err != nil {
		return apiv1.CloudEstimate{}, err
	}
	e.Warnings = s.warnings()
	// An adapter marks a network without a route to the internet (a
	// private subnet without NAT) with Reason no_egress: its servers get
	// no public address, so the controller reaches them only over a VPN or
	// peering that routes to it (card PD2).
	if n, ok := findOption(c.Networks, req.Network); ok && n.Reason == apiv1.NetworkNoEgress {
		e.Warnings = append(e.Warnings, apiv1.CloudWarning{Code: "network_no_egress",
			Message: fmt.Sprintf("network %s: %s; its servers get no public address and the controller can reach them only over a VPN or peering",
				n.ID, cmp.Or(n.Detail, "has no route to the internet"))})
	}
	e.HighCostThresholdUSDMicros = ss.set.HighCostThresholdUSDMicros
	e.HighCost = e.MonthlyUSDMicros > ss.set.HighCostThresholdUSDMicros
	if e.CurrencyRateMissing {
		// v49: shown in the provider's currency; not provisionable yet.
		e.HighCost = false
		e.Warnings = append(e.Warnings, apiv1.CloudWarning{Code: "currency_rate_missing", Field: "currency_rates",
			Message: rateMissingMessage(e.NativeCurrency)})
	}
	// The inbound rules the adapter will create or reuse (card CS7):
	// operators see which ports open to which sources before paying. The
	// controller's own access opens to its egress addresses only (PD2).
	img, _ := findOption(c.Images, req.Image)
	// Card D5: servers whose nameserver switch will be on (placement
	// groups or the cluster default) also list UDP and TCP 53.
	ns := s.nameserverPlanned(ctx, req.Placement)
	e.Firewall = planFirewall(ctx, ss.p, ss.cred, req, img.OS, ControlAccess{Sources: s.Egress().Addresses, ControlPort: s.controlPort()}, ns)
	return e, nil
}

// checkPackage refuses (no_package, field image) an image without
// Eridian when controller.cloud.packages has nothing to install on it:
// the server would boot and never enroll. Adapters mark images with
// Eridian preinstalled (CloudOption.Eridian); the check itself is the
// same for every provider.
func (s *Service) checkPackage(c apiv1.CloudCatalog, req apiv1.CloudProvisionRequest) error {
	img, _ := findOption(c.Images, req.Image)
	if img.Eridian {
		return nil
	}
	var size apiv1.CloudSize
	for _, z := range c.Sizes {
		if z.ID == req.Size {
			size = z
		}
	}
	platOS, arch, ok := s.packageFor(img, size)
	if ok {
		return nil
	}
	return precondition("no_package",
		"image %q does not include Eridian and controller.cloud.packages has no %s %s package to install on first boot; add one or pick an image with Eridian preinstalled",
		req.Image, platOS, cmp.Or(arch, "any-arch")).WithField("image").WithDetail("os", platOS).WithDetail("arch", arch)
}

// warnings are the non-blocking problems of every request.
func (s *Service) warnings() []apiv1.CloudWarning {
	var out []apiv1.CloudWarning
	if e := s.Egress(); len(e.Addresses) == 0 {
		msg := "the controller's egress address is not known yet; provisioning detects it again or refuses (set cloud.egress_addresses)"
		if e.Error != "" {
			msg = "the controller's egress address is unknown (" + e.Error + "); set cloud.egress_addresses or fix cloud.egress_probe_url"
		}
		out = append(out, apiv1.CloudWarning{Code: "no_egress", Message: msg})
	}
	if err := s.requireInstaller(); err != nil {
		out = append(out, apiv1.CloudWarning{Code: "no_installer", Message: errorMessage(err)})
	}
	return out
}

// ---- idempotency ----

type requestRecord struct {
	ProvisionID string `json:"provision_id"`
	RequestHash string `json:"request_hash"`
}

func requestKey(user, key string) string {
	h := sha256.Sum256([]byte(user + "\n" + key))
	return "creq." + hex.EncodeToString(h[:16])
}

func requestHash(req apiv1.CloudProvisionRequest) string {
	req.ConfirmMonthlyUSDMicros, req.ConfirmHighCost, req.Roles, req.NamePrefix, req.MaxAttempts = 0, false, req.ServerRoles(), req.Prefix(), req.Attempts()
	req.ConfirmCurrencyRate = ""
	h := sha256.Sum256(mustJSON(req))
	return hex.EncodeToString(h[:])
}

// replay returns the provision an earlier request with the same key
// created ("" if none); a different request under the key is a conflict.
func replay(r *store.ReadTx, user string, req apiv1.CloudProvisionRequest) (string, error) {
	if req.IdempotencyKey == "" {
		return "", nil
	}
	res, err := r.Get(apiv1.ResourceCloudRequest, requestKey(user, req.IdempotencyKey))
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rec requestRecord
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "decode cloud request")
	}
	if rec.RequestHash != requestHash(req) {
		return "", apiv1.NewError(apiv1.CodeConflict, "idempotency_key was already used for a different request").
			WithField("idempotency_key").WithDetail("provision_id", rec.ProvisionID)
	}
	return rec.ProvisionID, nil
}

func provisionKey(id string) string { return JobProvision + ":" + id }
func cleanupKey(id string) string   { return JobCleanup + ":" + id }

// CreateProvision starts provisioning after the operator confirmed the
// current estimate. created is false when an earlier request with the same
// idempotency key already created the provision (which is returned).
func (s *Service) CreateProvision(ctx context.Context, actor apiv1.Actor, req apiv1.CloudProvisionRequest) (p apiv1.CloudProvision, created bool, err error) {
	if err := req.Validate(); err != nil {
		return p, false, err
	}
	if actor.Kind != apiv1.ActorUser {
		return p, false, apiv1.NewError(apiv1.CodePermissionDenied, "provisioning is started by users")
	}
	st, err := s.store()
	if err != nil {
		return p, false, err
	}
	var prior string
	if err := st.View(ctx, func(r *store.ReadTx) error {
		prior, err = replay(r, actor.ID, req)
		return err
	}); err != nil {
		return p, false, err
	}
	if prior != "" {
		p, err = s.GetProvision(ctx, prior)
		return p, false, err
	}
	if req.ConfirmMonthlyUSDMicros == 0 {
		// v49: without a USD rate there is no amount to confirm yet; say
		// which setting is missing instead.
		if est, eerr := s.Estimate(ctx, req); eerr == nil && est.CurrencyRateMissing {
			return p, false, rateMissingError(est.NativeCurrency)
		}
		return p, false, apiv1.NewError(apiv1.CodeInvalidArgument,
			"confirm_monthly_usd_micros is required: review POST /api/v1/cloud-provisions/estimate and repeat its monthly_usd_micros").
			WithField("confirm_monthly_usd_micros")
	}
	// Card PD2: the controller dials new servers itself; it needs its
	// installer and the egress address the servers' firewall opens to.
	if err := s.requireInstaller(); err != nil {
		return p, false, err
	}
	if _, err := s.egressSources(ctx); err != nil {
		return p, false, err
	}
	if needsSetup(req.Placement, req.Shares) && s.opts.Setup == nil {
		return p, false, precondition("no_node_setup", "this controller cannot place new servers or assign shares on enrollment")
	}
	est, err := s.Estimate(ctx, req)
	if err != nil {
		return p, false, err
	}
	// v49: a provider billing in another currency needs the controller's
	// USD rate, and the rate the operator reviewed.
	if est.CurrencyRateMissing {
		return p, false, rateMissingError(est.NativeCurrency)
	}
	if est.NativeCurrency != "" && req.ConfirmCurrencyRate != est.CurrencyRate {
		return p, false, precondition("currency_rate_changed",
			"the USD rate for %s is now %s, not the reviewed %q (cloud settings currency_rates); review the estimate again",
			est.NativeCurrency, est.CurrencyRate, req.ConfirmCurrencyRate).WithField("confirm_currency_rate").
			WithDetail("currency", est.NativeCurrency).WithDetail("currency_rate", est.CurrencyRate)
	}
	if est.MonthlyUSDMicros != req.ConfirmMonthlyUSDMicros {
		return p, false, precondition("cost_changed", "the estimate is now %d micro-USD per month, not the confirmed %d; review it again",
			est.MonthlyUSDMicros, req.ConfirmMonthlyUSDMicros).WithField("confirm_monthly_usd_micros").
			WithDetail("monthly_usd_micros", strconv.FormatInt(est.MonthlyUSDMicros, 10))
	}
	// Server-enforced extra confirmation above the controller's
	// high-cost threshold (cloud settings, card CS6).
	if est.HighCost && !req.ConfirmHighCost {
		return p, false, precondition("high_cost_unconfirmed",
			"the estimate of $%.2f per month is above the high-cost threshold of $%.2f; confirm it explicitly (confirm_high_cost)",
			float64(est.MonthlyUSDMicros)/1e6, float64(est.HighCostThresholdUSDMicros)/1e6).WithField("confirm_high_cost").
			WithDetail("monthly_usd_micros", strconv.FormatInt(est.MonthlyUSDMicros, 10)).
			WithDetail("threshold_usd_micros", strconv.FormatInt(est.HighCostThresholdUSDMicros, 10))
	}
	id := apiv1.NewID(apiv1.PrefixCloudProvision)
	err = st.Update(ctx, func(tx *store.Tx) error {
		// Re-check under the write lock: a concurrent retry with the same
		// key, or a disconnect since the estimate.
		if prior, err = replay(&tx.ReadTx, actor.ID, req); err != nil || prior != "" {
			return err
		}
		res, err := tx.Get(apiv1.ResourceCloudAccount, req.AccountID)
		if err != nil {
			return err
		}
		a, err := decodeAccount(res)
		if err != nil {
			return err
		}
		if err := requireConnected(a); err != nil {
			return err
		}
		if err := checkSetupRefs(&tx.ReadTx, req.Placement, req.Shares); err != nil {
			return err
		}
		job, err := tx.Enqueue(store.JobSpec{Type: JobProvision, Payload: mustJSON(map[string]string{"id": id}),
			MaxAttempts: req.Attempts(), DedupeKey: provisionKey(id), Actor: actor})
		if err != nil {
			return err
		}
		now := tx.Now()
		// The reviewed firewall plan is recorded once, on the provision
		// (v34), not repeated inside its estimate.
		reviewed := est
		reviewed.Firewall = nil
		p = apiv1.CloudProvision{Schema: apiv1.SchemaCloudProvision, ID: id, AccountID: a.ID, Provider: a.Provider,
			Region: req.Region, Image: req.Image, Size: req.Size, Network: req.Network, DiskGiB: req.DiskGiB,
			Quantity: req.Quantity, NamePrefix: req.Prefix(), Roles: req.ServerRoles(), Estimate: reviewed, Firewall: est.Firewall,
			Approval: req.ApprovalPolicy(), OpenWeb: req.OpenWeb,
			State: apiv1.CloudQueued, Step: "queued", MaxAttempts: req.Attempts(), JobID: job.ID,
			IdempotencyKey: req.IdempotencyKey, CreatedBy: actor.ID, CreatedAt: now, UpdatedAt: now}
		if est.DiskIncluded {
			p.DiskGiB = est.DiskGiB // v49: the size's included disk
		}
		if !req.Placement.Empty() {
			p.Placement = req.Placement
		}
		if len(req.Shares) > 0 {
			p.Shares = req.Shares
		}
		for i := range req.Quantity {
			p.Servers = append(p.Servers, apiv1.CloudServer{Index: i + 1, Name: fmt.Sprintf("%s-%02d", p.NamePrefix, i+1), State: apiv1.CloudServerPending})
		}
		rev, err := tx.Create(apiv1.ResourceCloudProvision, id, provisionDoc(p), store.Change{Actor: actor, Summary: "provisioning requested",
			EventData: mustJSON(map[string]any{"account_id": a.ID, "provider": a.Provider, "region": req.Region, "size": req.Size,
				"quantity": req.Quantity, "monthly_usd_micros": est.MonthlyUSDMicros})})
		if err != nil {
			return err
		}
		p.Revision = rev.Number
		if req.IdempotencyKey != "" {
			_, err = tx.Create(apiv1.ResourceCloudRequest, requestKey(actor.ID, req.IdempotencyKey),
				mustJSON(requestRecord{ProvisionID: id, RequestHash: requestHash(req)}), store.Change{Actor: actor, Summary: "idempotency key recorded"})
		}
		return err
	})
	if err != nil {
		return apiv1.CloudProvision{}, false, err
	}
	if prior != "" {
		p, err = s.GetProvision(ctx, prior)
		return p, false, err
	}
	s.nudge()
	return p, true, nil
}

// needsSetup reports whether a provision writes anything to its nodes.
func needsSetup(pl *apiv1.CloudPlacement, shares []apiv1.CloudShareAssignment) bool {
	return !pl.Empty() || len(shares) > 0
}

// checkSetupRefs fails when a referenced site, group or share does not
// exist (failed_precondition with the request field).
func checkSetupRefs(r *store.ReadTx, pl *apiv1.CloudPlacement, shares []apiv1.CloudShareAssignment) error {
	missing := func(kind apiv1.ResourceKind, id, field string) error {
		if _, err := r.Get(kind, id); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return precondition("not_found", "%s %s does not exist", kind, id).WithField(field)
			}
			return err
		}
		return nil
	}
	if pl != nil {
		if pl.SiteID != "" {
			if err := missing(apiv1.ResourceSite, pl.SiteID, "placement.site_id"); err != nil {
				return err
			}
		}
		for i, g := range pl.GroupIDs {
			if err := missing(apiv1.ResourceGroup, g, fmt.Sprintf("placement.group_ids[%d]", i)); err != nil {
				return err
			}
		}
	}
	for i, sh := range shares {
		if err := missing(apiv1.ResourceShare, sh.ShareID, fmt.Sprintf("shares[%d].share_id", i)); err != nil {
			return err
		}
	}
	return nil
}

// GetProvision returns one provision.
func (s *Service) GetProvision(ctx context.Context, id string) (p apiv1.CloudProvision, err error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudProvision); err != nil {
		return p, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return p, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceCloudProvision, id)
		if err != nil {
			return err
		}
		if p, err = decodeProvision(res); err == nil {
			p = present(r, p)
		}
		return err
	})
	return p, err
}

// ListProvisions pages provisions by ID, optionally for one account.
func (s *Service) ListProvisions(ctx context.Context, accountID, after string, limit int) ([]apiv1.CloudProvision, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	out := []apiv1.CloudProvision{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		for len(out) < limit {
			page, err := r.List(apiv1.ResourceCloudProvision, after, 1000)
			if err != nil {
				return err
			}
			for _, res := range page {
				after = res.ID
				p, err := decodeProvision(res)
				if err != nil {
					return err
				}
				if accountID == "" || p.AccountID == accountID {
					out = append(out, present(r, p))
					if len(out) == limit {
						return nil
					}
				}
			}
			if len(page) < 1000 {
				return nil
			}
		}
		return nil
	})
	return out, err
}

// errCanceled stops provision-worker writes once an operator canceled.
var errCanceled = fmt.Errorf("cloud provision canceled")

// mutate applies fn to the current provision and writes it (expected 0:
// current revision). Provision-worker writes (worker true) get errCanceled
// once the provision was canceled, so they never overwrite a cancel;
// recordAlways lets a worker still store what exists at the provider.
func (s *Service) mutate(ctx context.Context, id string, actor apiv1.Actor, expected uint64, worker bool, summary string,
	fn func(tx *store.Tx, p *apiv1.CloudProvision) ([]apiv1.Event, error)) (apiv1.CloudProvision, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.CloudProvision{}, err
	}
	var p apiv1.CloudProvision
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceCloudProvision, id)
		if err != nil {
			return err
		}
		if p, err = decodeProvision(res); err != nil {
			return err
		}
		if worker && p.State == apiv1.CloudCanceled {
			return errCanceled
		}
		if expected == 0 {
			expected = res.Revision
		} else if err := apiv1.CheckRevision(apiv1.ResourceCloudProvision, id, expected, res.Revision); err != nil {
			return err
		}
		events, err := fn(tx, &p)
		if err != nil {
			return err
		}
		p.UpdatedAt = tx.Now()
		rev, err := tx.Update(apiv1.ResourceCloudProvision, id, expected, provisionDoc(p), store.Change{Actor: actor, Summary: summary,
			EventData: mustJSON(map[string]any{"state": p.State, "account_id": p.AccountID})})
		if err != nil {
			return err
		}
		p.Revision = rev.Number
		for _, ev := range events {
			if ev.Actor.Kind == "" {
				ev.Actor = actor
			}
			ev.Source = apiv1.Source{Role: apiv1.RoleController}
			ev.Subject = apiv1.Subject{Kind: apiv1.ResourceCloudProvision, ID: id}
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		return nil
	})
	return p, err
}

// approvedNode reports whether the server's node is approved (in use).
func approvedNode(r *store.ReadTx, sv apiv1.CloudServer) bool {
	if sv.NodeID == "" {
		return false
	}
	n, ok := readNode(r, sv.NodeID)
	return ok && n.Membership == apiv1.MembershipApproved
}

// queueCleanup marks the servers pick selects for deletion (those whose
// instance may exist) and enqueues the cleanup job in tx.
func queueCleanup(tx *store.Tx, p *apiv1.CloudProvision, actor apiv1.Actor, pick func(sv apiv1.CloudServer) bool) (int, error) {
	n := 0
	for i := range p.Servers {
		sv := &p.Servers[i]
		if pick(*sv) && sv.State.MayExist() {
			sv.State = apiv1.CloudServerDeleting
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	job, err := tx.Enqueue(store.JobSpec{Type: JobCleanup, Payload: mustJSON(map[string]string{"id": p.ID}),
		MaxAttempts: cleanupAttempts, DedupeKey: cleanupKey(p.ID), Actor: actor})
	if err != nil {
		return 0, err
	}
	p.Cleanup, p.CleanupJobID = "pending", job.ID
	return n, nil
}

// Cancel stops a queued, running or awaiting-approval provision. Servers
// whose node is not approved are deleted (pending nodes revoked, unused
// invitations withdrawn) by the cleanup job; approved servers are kept.
func (s *Service) Cancel(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.CloudProvision, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudProvision); err != nil {
		return apiv1.CloudProvision{}, err.(*apiv1.Error).WithField("id")
	}
	p, err := s.mutate(ctx, id, actor, expected, false, "provisioning canceled", func(tx *store.Tx, p *apiv1.CloudProvision) ([]apiv1.Event, error) {
		cur := present(&tx.ReadTx, *p)
		if cur.State == apiv1.CloudFailed || cur.State == apiv1.CloudCanceled || cur.State == apiv1.CloudCompleted {
			return nil, precondition("terminal", "provision is already %s", cur.State).WithDetail("state", string(cur.State))
		}
		p.State, p.Step = apiv1.CloudCanceled, "canceled"
		n, err := queueCleanup(tx, p, actor, func(sv apiv1.CloudServer) bool { return !approvedNode(&tx.ReadTx, sv) })
		return []apiv1.Event{{Type: "cloud_provision.canceled", Data: mustJSON(map[string]any{"servers_to_delete": n})}}, err
	})
	if err != nil {
		return p, err
	}
	if st, err := s.store(); err == nil && p.JobID != "" {
		if err := st.Cancel(ctx, p.JobID, actor); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			s.log.Warn("cancel provision job", "id", id, "job", p.JobID, "err", err)
		}
	}
	s.mu.Lock()
	if cancel := s.running[id]; cancel != nil {
		cancel()
	}
	s.mu.Unlock()
	s.nudge()
	return s.GetProvision(ctx, id)
}

// Retry starts a new run for a failed or canceled provision once its
// cleanup finished: servers that were deleted or never created are created
// again; enrolled servers are kept. The account must be connected.
func (s *Service) Retry(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.CloudProvision, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudProvision); err != nil {
		return apiv1.CloudProvision{}, err.(*apiv1.Error).WithField("id")
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.CloudProvision{}, apiv1.NewError(apiv1.CodePermissionDenied, "provisions are retried by users")
	}
	p, err := s.mutate(ctx, id, actor, expected, false, "provisioning retried", func(tx *store.Tx, p *apiv1.CloudProvision) ([]apiv1.Event, error) {
		if p.State != apiv1.CloudFailed && p.State != apiv1.CloudCanceled {
			return nil, precondition("not_retryable", "only failed or canceled provisions can be retried (state %s)", p.State).
				WithDetail("state", string(p.State))
		}
		if p.Cleanup == "pending" {
			return nil, precondition("cleanup_pending", "cleanup is still running; retry once it finished")
		}
		res, err := tx.Get(apiv1.ResourceCloudAccount, p.AccountID)
		if err != nil {
			return nil, err
		}
		a, err := decodeAccount(res)
		if err != nil {
			return nil, err
		}
		if err := requireConnected(a); err != nil {
			return nil, err
		}
		redo := 0
		for i := range p.Servers {
			sv := &p.Servers[i]
			switch sv.State {
			case apiv1.CloudServerDeleted, apiv1.CloudServerPending:
				gen := sv.Generation
				if sv.State == apiv1.CloudServerDeleted {
					gen++ // a new instance, never the deleted one
				}
				*sv = apiv1.CloudServer{Index: sv.Index, Name: sv.Name, State: apiv1.CloudServerPending, Generation: gen}
				redo++
			case apiv1.CloudServerDeleting, apiv1.CloudServerFailed:
				return nil, precondition("cleanup_failed", "server %s was not cleaned up; remove it first", sv.Name)
			}
		}
		if redo == 0 {
			return nil, precondition("nothing_to_retry", "every server is enrolled; nothing to retry")
		}
		job, err := tx.Enqueue(store.JobSpec{Type: JobProvision, Payload: mustJSON(map[string]string{"id": id}),
			MaxAttempts: p.MaxAttempts, DedupeKey: provisionKey(id), Actor: actor})
		if err != nil {
			return nil, err
		}
		p.State, p.Step, p.JobID = apiv1.CloudQueued, "queued for retry", job.ID
		p.ErrorCode, p.Error = "", ""
		return []apiv1.Event{{Type: "cloud_provision.retried", Data: mustJSON(map[string]any{"servers": redo})}}, nil
	})
	if err != nil {
		return p, err
	}
	s.nudge()
	return s.GetProvision(ctx, id)
}

// RemoveServer deletes one server's instance. Its node must not be in use:
// approved nodes are decommissioned first (POST
// /api/v1/nodes/{id}/decommission); pending nodes are revoked. Removing a
// server whose cleanup failed queues the cleanup again.
func (s *Service) RemoveServer(ctx context.Context, actor apiv1.Actor, id string, index int, expected uint64) (apiv1.CloudProvision, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudProvision); err != nil {
		return apiv1.CloudProvision{}, err.(*apiv1.Error).WithField("id")
	}
	p, err := s.mutate(ctx, id, actor, expected, false, "server removal requested", func(tx *store.Tx, p *apiv1.CloudProvision) ([]apiv1.Event, error) {
		if index < 1 || index > len(p.Servers) {
			return nil, apiv1.Errorf(apiv1.CodeNotFound, "provision %s has no server %d", id, index).WithField("index")
		}
		if !p.State.Terminal() {
			return nil, precondition("provision_running", "provision is %s; cancel it or wait until it finished", p.State)
		}
		sv := p.Servers[index-1]
		if !sv.State.MayExist() {
			return nil, precondition("not_present", "server %s has no instance (state %s)", sv.Name, sv.State)
		}
		if approvedNode(&tx.ReadTx, sv) {
			return nil, precondition("node_in_use", "node %s of server %s is approved; drain, hold and decommission it first", sv.NodeID, sv.Name).
				WithDetail("node_id", sv.NodeID)
		}
		if _, err := queueCleanup(tx, p, actor, func(x apiv1.CloudServer) bool { return x.Index == index }); err != nil {
			return nil, err
		}
		return []apiv1.Event{{Type: "cloud_provision.server_removal", Data: mustJSON(map[string]any{"index": index, "node_id": sv.NodeID, "instance_id": sv.InstanceID})}}, nil
	})
	if err != nil {
		return p, err
	}
	s.nudge()
	return s.GetProvision(ctx, id)
}

// serverToken is the provider idempotency token of a server generation.
func serverToken(id string, sv apiv1.CloudServer) string {
	t := id + "-" + strconv.Itoa(sv.Index)
	if sv.Generation > 0 {
		t += "-g" + strconv.Itoa(sv.Generation)
	}
	return t
}
