package vultr

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// instance is a GET /instances entry.
type instance struct {
	ID              string   `json:"id"`
	Region          string   `json:"region"`
	Plan            string   `json:"plan"`
	OSID            int      `json:"os_id"`
	Label           string   `json:"label"`
	Hostname        string   `json:"hostname"`
	Tags            []string `json:"tags"`
	MainIP          string   `json:"main_ip"`
	V6MainIP        string   `json:"v6_main_ip"`
	Status          string   `json:"status"`       // pending, active, suspended, resizing
	PowerStatus     string   `json:"power_status"` // running, stopped
	ServerStatus    string   `json:"server_status"`
	FirewallGroupID string   `json:"firewall_group_id"`
	DateCreated     string   `json:"date_created"`
}

func (in instance) hasTag(t string) bool { return slices.Contains(in.Tags, t) }

// state maps Vultr's status fields: pending while being deployed, running
// once active and powered on, terminated when halted (a stopped instance
// is not serving; Vultr still bills it), failed when suspended. Card B8
// (real API): a new instance turns "active" with power_status "stopped"
// while server_status is still "none", "locked" or "installingbooting";
// that is setup, not a halt, so it stays pending until server_status is
// "ok" (the mock went straight from pending to running).
func (in instance) state() cloud.InstanceState {
	switch in.Status {
	case "pending":
		return cloud.InstancePending
	case "suspended":
		return cloud.InstanceFailed
	case "active", "resizing":
		if in.PowerStatus == "stopped" {
			if in.ServerStatus != "ok" {
				return cloud.InstancePending
			}
			return cloud.InstanceTerminated
		}
		return cloud.InstanceRunning
	}
	return cloud.InstancePending
}

func (in instance) cloud() cloud.Instance {
	out := cloud.Instance{ID: in.ID, State: in.state(), OS: "linux"}
	if in.MainIP != "" && in.MainIP != "0.0.0.0" {
		out.Address, out.Public = in.MainIP, true
	}
	return out
}

// tokenTag is the tag carrying token.
func tokenTag(token string) string { return TokenTag + token }

var tagSafe = regexp.MustCompile(`[^A-Za-z0-9._:=@/+-]`)

// tags are the instance's tags: the token and the engine's tags as
// key=value (sorted; characters outside a conservative set become "_").
func tags(token string, extra map[string]string) []string {
	out := []string{tokenTag(token)}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, tagSafe.ReplaceAllString(k+"="+extra[k], "_"))
	}
	return out
}

var hostnameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// byToken lists the instances tagged with token (any region).
func (p *Provider) byToken(ctx context.Context, a *account, token string) ([]instance, error) {
	var out []instance
	tag := tokenTag(token)
	err := restapi.Cursor(ctx, 20, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			Instances []instance `json:"instances"`
			Meta      meta       `json:"meta"`
		}
		q := url.Values{"tag": {tag}, "per_page": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/instances", q, nil, &page); err != nil {
			return "", err
		}
		for _, in := range page.Instances {
			if in.hasTag(tag) { // the filter is the API's; check it
				out = append(out, in)
			}
		}
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	sortOldest(out)
	return out, nil
}

// sortOldest orders instances oldest first (date_created is RFC 3339;
// ties by ID), so every caller agrees which one to keep.
func sortOldest(list []instance) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].DateCreated != list[j].DateCreated {
			return list[i].DateCreated < list[j].DateCreated
		}
		return list[i].ID < list[j].ID
	})
}

// Find implements cloud.Provider: the instance tagged with token in
// region (the oldest when several are).
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, nil
	}
	list, err := p.byToken(ctx, a, token)
	if err != nil {
		return nil, err
	}
	for _, in := range list {
		if in.Region == region {
			c := in.cloud()
			return &c, nil
		}
	}
	return nil, nil
}

// createBody is POST /instances.
type createBody struct {
	Region          string   `json:"region"`
	Plan            string   `json:"plan"`
	OSID            int      `json:"os_id"`
	Label           string   `json:"label"`
	Hostname        string   `json:"hostname"`
	Tags            []string `json:"tags"`
	FirewallGroupID string   `json:"firewall_group_id"`
	EnableIPv6      bool     `json:"enable_ipv6"`
	Backups         string   `json:"backups"`
	DDOSProtection  bool     `json:"ddos_protection"`
	ActivationEmail bool     `json:"activation_email"`
	UserData        string   `json:"user_data"`
}

// maxUserData bounds the first-boot data (base64 of it is sent).
// Vultr's limit is not documented in the reachable sources; cloud-init
// data of this size is accepted by every provider Eridian supports.
const maxUserData = 64 << 10

// Create implements cloud.Provider. Order: checks (plan offered and in
// stock, Linux image, public network), then, holding the token's lock,
// a lookup by the token tag; the firewall group is made ready before the
// instance is created with it attached, so the server never runs
// unfiltered. A lost answer is followed by another lookup; duplicates
// made by a concurrent process are removed (oldest wins).
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	switch {
	case req.Token == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "vultr: idempotency token required"))
	case !regionRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "%q is not a Vultr region ID", req.Region)
	case req.Network != "" && req.Network != PublicNetwork:
		return cloud.Instance{}, invalid("network", "network %q is not offered (Vultr servers use %q)", req.Network, PublicNetwork)
	case len(req.Control.Sources) == 0:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"vultr: the controller's egress address is required to open SSH and the control port to it"))
	}
	pl, err := p.planOf(ctx, a, req.Size, req.Region)
	if err != nil {
		return cloud.Instance{}, err
	}
	im, err := p.resolve(ctx, a, req.Region, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	if im.Disabled {
		return cloud.Instance{}, invalid("image", "%s cannot be used: %s", im.Name, im.Detail)
	}
	osID, _ := strconv.Atoi(im.ID)
	name := strings.ToLower(req.Name)
	if !hostnameRe.MatchString(name) {
		return cloud.Instance{}, invalid("name", "%q is not a valid host name", req.Name)
	}
	ud, err := cloud.LinuxUserData(req.Bootstrap)
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(ud) > maxUserData {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "vultr: first-boot data is larger than %d bytes", maxUserData))
	}

	unlock := p.lock(a.ck + "|token|" + req.Token)
	defer unlock()
	if have, err := p.byToken(ctx, a, req.Token); err != nil {
		return cloud.Instance{}, err
	} else if in, ok := inRegion(have, req.Region); ok {
		return in.cloud(), nil
	}
	stock, err := p.availability(ctx, a, req.Region)
	if err != nil {
		return cloud.Instance{}, err
	}
	if !stock[pl.ID] {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeUnavailable,
			"vultr: plan %s is sold out in %s; pick another plan or region", pl.ID, req.Region).WithField("size").WithDetail("reason", ReasonSoldOut))
	}
	g, err := p.ensureGroup(ctx, a, groupSpec{roles: req.Bootstrap.Roles, web: req.Web, ctl: req.Control})
	if err != nil {
		return cloud.Instance{}, err
	}
	body := createBody{Region: req.Region, Plan: pl.ID, OSID: osID, Label: name, Hostname: name,
		Tags: tags(req.Token, req.Tags), FirewallGroupID: g, EnableIPv6: true, Backups: "disabled",
		UserData: base64.StdEncoding.EncodeToString([]byte(ud))}
	var out struct {
		Instance instance `json:"instance"`
	}
	err = a.c.Do(ctx, http.MethodPost, "/instances", nil, body, &out)
	if err != nil {
		cerr := classify(err)
		if cloud.IsPermanent(cerr) {
			// The cached group may be gone (deleted by hand): look it up
			// again on the next call instead of reusing a stale ID.
			p.forgetGroup(g)
			return cloud.Instance{}, cerr
		}
		// The answer may be lost after Vultr created it: look again.
		if have, ferr := p.byToken(ctx, a, req.Token); ferr == nil {
			if in, ok := inRegion(have, req.Region); ok {
				p.log.Info("vultr: create answer lost; found the instance by its token", "instance", in.ID)
				return in.cloud(), nil
			}
		}
		return cloud.Instance{}, cerr
	}
	if out.Instance.ID == "" {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "vultr: create answered without an instance ID; looking it up by its token on retry")
	}
	return p.dedupe(ctx, a, req, out.Instance), nil
}

func inRegion(list []instance, region string) (instance, bool) {
	for _, in := range list {
		if in.Region == region {
			return in, true
		}
	}
	return instance{}, false
}

// dedupe makes sure one token has one instance: when another process
// created one for the same token concurrently, the oldest is kept and
// the one just created is deleted. Lookup failures keep mine (the engine
// records it; a later Find returns the oldest).
func (p *Provider) dedupe(ctx context.Context, a *account, req cloud.CreateRequest, mine instance) cloud.Instance {
	list, err := p.byToken(ctx, a, req.Token)
	if err != nil {
		return mine.cloud()
	}
	var same []instance
	for _, in := range list {
		if in.Region == req.Region {
			same = append(same, in)
		}
	}
	if len(same) < 2 || same[0].ID == mine.ID {
		return mine.cloud()
	}
	p.log.Warn("vultr: another instance already carries this token; deleting the one just created", "kept", same[0].ID, "deleted", mine.ID)
	if err := p.del(ctx, a, mine.ID); err != nil {
		p.log.Error("vultr: could not delete the duplicate instance; delete it by hand", "instance", mine.ID, "error", err)
	}
	return same[0].cloud()
}

// Get implements cloud.Provider.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	in, err := p.get(ctx, a, id)
	if err != nil || in == nil {
		return nil, err
	}
	c := in.cloud()
	return &c, nil
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

func (p *Provider) get(ctx context.Context, a *account, id string) (*instance, error) {
	if !idRe.MatchString(id) {
		return nil, invalid("instance_id", "%q is not a Vultr instance ID", id)
	}
	var out struct {
		Instance instance `json:"instance"`
	}
	err := a.c.Do(ctx, http.MethodGet, "/instances/"+id, nil, nil, &out)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err)
	}
	return &out.Instance, nil
}

// Delete implements cloud.Provider: the instance and its included disk
// go together; Eridian creates nothing else per server (the firewall
// group is shared and kept). A missing instance is deleted.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !idRe.MatchString(id) {
		return invalid("instance_id", "%q is not a Vultr instance ID", id)
	}
	return p.del(ctx, a, id)
}

func (p *Provider) del(ctx context.Context, a *account, id string) error {
	err := a.c.Do(ctx, http.MethodDelete, "/instances/"+id, nil, nil, nil)
	if err == nil || restapi.Status(err) == http.StatusNotFound {
		return nil
	}
	return classify(err)
}

// clearedUserData replaces the first-boot data once the bootstrap is
// revoked: GET /instances/{id}/user-data returns user data to anyone
// holding an API key of the account (contract v49 §7.3).
const clearedUserData = "#cloud-config\n# Eridian: first-boot data removed after the bootstrap was revoked\n"

// ClearBootstrap implements cloud.BootstrapClearer: PATCH
// /instances/{id} with only user_data (never hostname: changing the
// hostname reinstalls the server).
func (p *Provider) ClearBootstrap(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !idRe.MatchString(id) {
		return invalid("instance_id", "%q is not a Vultr instance ID", id)
	}
	body := map[string]string{"user_data": base64.StdEncoding.EncodeToString([]byte(clearedUserData))}
	err = a.c.Do(ctx, http.MethodPatch, "/instances/"+id, nil, body, nil)
	if restapi.Status(err) == http.StatusNotFound {
		return nil
	}
	return classify(err)
}
