package ovh

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Idempotency. Nova has no client token and does not make server names
// unique, so the adapter builds the guarantee itself:
//
//  1. creates of one token are serialised in this process (mutex);
//  2. the token's server is looked up first: name serverName(token)
//     (Nova's name filter) and metadata eridian-token=<token> (decides);
//  3. a Nova keypair eridian-lock-<name> is created before the server and
//     deleted once the server is listed. Nova keypair names are unique
//     per user (POST /os-keypairs answers 409 for a taken name), so a
//     second controller process holding the same credential cannot create
//     the server at the same time. The lock's public key is derived from
//     a per-process secret and the token, so this process recognises its
//     own lock after a lost answer. A lock older than LockStale without a
//     server is taken over (its creator died); only then could two
//  4. a create whose answer was lost is looked up again (Nova records the
//     server before it answers 202) before anything is sent again; if it
//     is not listed (the request may still be in Nova's API), this process
//     sends no new create for the token until LostCreateWait has passed
//     (a restarted process does not hold the lock: it waits LockStale).
//     server before it answers 202) before anything is sent again.
//
// The keypair is never given to the server (no key_name): its private
// half does not exist anywhere.

var serverIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var flavorNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)

type nServer struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	TaskState *string           `json:"OS-EXT-STS:task_state"`
	Metadata  map[string]string `json:"metadata"`
	Addresses map[string][]struct {
		Addr    string `json:"addr"`
		Version int    `json:"version"`
		Type    string `json:"OS-EXT-IPS:type"`
	} `json:"addresses"`
	Fault *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"fault"`
	Volumes []struct {
		ID string `json:"id"`
	} `json:"os-extended-volumes:volumes_attached"`
}

func (s nServer) instance() cloud.Instance {
	inst := cloud.Instance{ID: s.ID, OS: "linux"}
	var v4, v6 []string
	nets := make([]string, 0, len(s.Addresses))
	for n := range s.Addresses {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	for _, n := range nets {
		for _, ad := range s.Addresses[n] {
			if ad.Version == 6 {
				v6 = append(v6, ad.Addr)
			} else {
				v4 = append(v4, ad.Addr)
			}
		}
	}
	pick := func(list []string) bool {
		for _, a := range list {
			if ip, err := netip.ParseAddr(a); err == nil && apiv1.PublicPrefix(netip.PrefixFrom(ip, ip.BitLen())) {
				inst.Address, inst.Public = a, true
				return true
			}
		}
		return false
	}
	if !pick(v4) && !pick(v6) {
		if len(v4) > 0 {
			inst.Address = v4[0]
		} else if len(v6) > 0 {
			inst.Address = v6[0]
		}
	}
	switch s.Status {
	case "ACTIVE":
		inst.State = cloud.InstanceRunning
	case "ERROR":
		inst.State = cloud.InstanceFailed
	case "SHUTOFF", "STOPPED", "DELETED", "SOFT_DELETED", "SHELVED", "SHELVED_OFFLOADED", "SUSPENDED", "PAUSED":
		inst.State = cloud.InstanceTerminated
	default: // BUILD, REBUILD, REBOOT, HARD_REBOOT, MIGRATING, RESIZE …
		inst.State = cloud.InstancePending
	}
	return inst
}

func (p *Provider) getServer(ctx context.Context, a *account, region, id string) (*nServer, error) {
	var r struct {
		Server nServer `json:"server"`
	}
	err := p.do(ctx, a, svcCompute, region, http.MethodGet, "/servers/"+id, nil, nil, &r)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err, RoleCompute)
	}
	if r.Server.Status == "DELETED" {
		return nil, nil
	}
	return &r.Server, nil
}

// findServer returns the server created with token (name filter, then
// metadata), nil if none; the oldest when several carry it.
func (p *Provider) findServer(ctx context.Context, a *account, region, token string) (*nServer, error) {
	var r struct {
		Servers []nServer `json:"servers"`
	}
	q := url.Values{"name": {"^" + serverName(token) + "$"}}
	if err := p.do(ctx, a, svcCompute, region, http.MethodGet, "/servers/detail", q, nil, &r); err != nil {
		return nil, classify(err, RoleCompute)
	}
	found := slices.DeleteFunc(r.Servers, func(s nServer) bool { return s.Metadata[TokenKey] != token || s.Status == "DELETED" })
	if len(found) == 0 {
		return nil, nil
	}
	if len(found) > 1 {
		p.log.Warn("ovh: several servers carry one token; using the first", "token", token, "count", len(found))
	}
	return &found[0], nil
}

type nPort struct {
	ID           string   `json:"id"`
	NetworkID    string   `json:"network_id"`
	DeviceID     string   `json:"device_id"`
	DeviceOwner  string   `json:"device_owner"`
	Groups       []string `json:"security_groups"`
	PortSecurity *bool    `json:"port_security_enabled"`
}

func (p *Provider) serverPorts(ctx context.Context, a *account, region, id string) ([]nPort, error) {
	var r struct {
		Ports []nPort `json:"ports"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/ports", url.Values{"device_id": {id}}, nil, &r); err != nil {
		return nil, classify(err, RoleNetwork)
	}
	return r.Ports, nil
}

// checkFiltered verifies that every port of the server has port security
// on, at least one security group and not the project's default group.
// ok false with nil error: no port yet (still building). A server that
// fails is stopped and the error is permanent.
func (p *Provider) checkFiltered(ctx context.Context, a *account, region string, s *nServer) (bool, error) {
	if _, ok := p.cachedVal(a, "filtered|"+s.ID); ok {
		return true, nil
	}
	ports, err := p.serverPorts(ctx, a, region, s.ID)
	if err != nil || len(ports) == 0 {
		return false, err
	}
	defaults, err := p.groupsNamed(ctx, a, region, DefaultGroup)
	if err != nil {
		return false, err
	}
	why := ""
	for _, pt := range ports {
		switch {
		case pt.PortSecurity != nil && !*pt.PortSecurity:
			why = "port security is off on port " + pt.ID
		case len(pt.Groups) == 0:
			why = "port " + pt.ID + " has no security group"
		case s.Metadata[FilterKey] == FilterHost:
			// Card B11: created with the default group on purpose (no room
			// for Eridian's groups); its own firewall filters, and the
			// default group is never changed.
		default:
			for _, d := range defaults {
				if slices.Contains(pt.Groups, d.ID) {
					why = "port " + pt.ID + " carries the project's default security group (open to everyone on OVHcloud)"
				}
			}
		}
	}
	if why == "" {
		p.remember(a, "filtered|"+s.ID, "1")
		return true, nil
	}
	if s.Status == "ACTIVE" {
		_ = p.do(ctx, a, svcCompute, region, http.MethodPost, "/servers/"+s.ID+"/action", nil, map[string]any{"os-stop": nil}, nil)
	}
	p.log.Warn("ovh: server is not filtered; stopped", "server", s.Name, "why", why)
	return false, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
		"ovh: server %s is not filtered by Eridian's security groups (%s); it was stopped and is not used (delete it, Eridian creates a new one)", s.Name, why))
}

// settle describes a server once its ports are verified filtered; until
// then it reads as pending.
func (p *Provider) settle(ctx context.Context, a *account, region string, s *nServer) (cloud.Instance, error) {
	inst := s.instance()
	if inst.State == cloud.InstanceFailed {
		if s.Fault != nil {
			p.log.Warn("ovh: server failed", "server", s.Name, "fault", s.Fault.Message)
		}
		return inst, nil
	}
	if inst.State == cloud.InstanceRunning || inst.State == cloud.InstancePending {
		ok, err := p.checkFiltered(ctx, a, region, s)
		if err != nil {
			return cloud.Instance{}, err
		}
		if !ok {
			inst.State = cloud.InstancePending
		}
	}
	return inst, nil
}

// ---- lock ----

// lockKey returns the lock keypair's public key line for token: derived
// from this process's secret, so only this process recognises it.
func (p *Provider) lockKey(token string) string {
	m := hmac.New(sha256.New, p.procKey)
	m.Write([]byte(token))
	seed := m.Sum(nil)
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	sp, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

type nKeypair struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
	CreatedAt string `json:"created_at"`
}

func (p *Provider) getLock(ctx context.Context, a *account, region, name string) (*nKeypair, error) {
	var r struct {
		Keypair nKeypair `json:"keypair"`
	}
	err := p.do(ctx, a, svcCompute, region, http.MethodGet, "/os-keypairs/"+name, nil, nil, &r)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err, RoleCompute)
	}
	return &r.Keypair, nil
}

func (p *Provider) dropLock(ctx context.Context, a *account, region, token string) {
	err := p.do(ctx, a, svcCompute, region, http.MethodDelete, "/os-keypairs/"+lockName(token), nil, nil, nil)
	if err != nil && restapi.Status(err) != http.StatusNotFound {
		p.log.Info("ovh: could not delete the create lock (kept until stale)", "lock", lockName(token), "err", cloud.ErrorMessage(classify(err, "")))
	}
}

// errBusy: another process creates the token's server.
func errBusy(name string) error {
	return apiv1.NewError(apiv1.CodeUnavailable, "ovh: another create of server "+name+" is in progress (create lock "+LockPrefix+name+"); retrying")
}

// takeLock creates the token's lock keypair; ok when this process holds it.
func (p *Provider) takeLock(ctx context.Context, a *account, region, token string) error {
	name, pub := lockName(token), p.lockKey(token)
	for attempt := 0; attempt < 2; attempt++ {
		err := p.do(ctx, a, svcCompute, region, http.MethodPost, "/os-keypairs", nil,
			map[string]any{"keypair": map[string]string{"name": name, "public_key": pub}}, nil)
		st := restapi.Status(err)
		if err == nil {
			return nil
		}
		if st != http.StatusConflict && st != 0 {
			return classify(err, RoleCompute)
		}
		// Taken (409) or the answer was lost: whose is it?
		k, gerr := p.getLock(ctx, a, region, name)
		if gerr != nil {
			return gerr
		}
		switch {
		case k == nil && st == 0:
			continue // the lost POST did nothing: try again
		case k == nil:
			continue // released meanwhile
		case k.PublicKey == pub:
			return nil // ours (an earlier attempt of this process)
		}
		at, perr := time.Parse(time.RFC3339Nano, strings.TrimSuffix(k.CreatedAt, "Z")+"Z")
		if perr != nil || p.opts.Now().Sub(at) < p.opts.LockStale || attempt > 0 {
			return errBusy(serverName(token))
		}
		p.log.Warn("ovh: taking over a stale create lock", "lock", name, "created_at", k.CreatedAt)
		p.dropLock(ctx, a, region, token)
	}
	return errBusy(serverName(token))
}

// ---- create ----

// sizeFlavor accepts "b3-8" and the v1 catalog form "b3-8@GRA11".
func sizeFlavor(size, region string) (string, bool) {
	f, r, found := strings.Cut(size, "@")
	if found && r != region {
		return "", false
	}
	return f, flavorNameRe.MatchString(f) && !windowsFlavor(f)
}

// Create creates one server, idempotent by req.Token (see "Idempotency"
// above): never two servers for one token. The server gets the managed
// security groups at create, on its public port, and is reported running
// only once its ports are verified filtered.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	flavorName, flavorOK := sizeFlavor(req.Size, req.Region)
	name := serverName(req.Token)
	switch {
	case req.Token == "" || name == "" || len(req.Token) > 255:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "ovh: idempotency token required (at most 255 characters)"))
	case !regionRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "ovh: %q is not a region", req.Region)
	case !flavorOK:
		return cloud.Instance{}, invalid("size", "ovh: %q is not a Linux flavor", req.Size)
	case req.Network != "" && req.Network != Network:
		return cloud.Instance{}, invalid("network", "ovh: network %q is not offered (only %q)", req.Network, Network)
	case strings.TrimSpace(req.Image) == "":
		return cloud.Instance{}, invalid("image", "ovh: image required")
	}
	l := p.lockOf(p.tokens, a.ck+"|"+req.Region+"|"+req.Token)
	l.Lock()
	defer l.Unlock()
	if s, err := p.findServer(ctx, a, req.Region, req.Token); err != nil {
		return cloud.Instance{}, err
	} else if s != nil {
		p.dropLock(ctx, a, req.Region, req.Token)
		return p.settle(ctx, a, req.Region, s)
	}
	if len(req.Control.Sources) == 0 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"ovh: the controller's egress address is required to open SSH and the control listener to it"))
	}
	net, err := p.publicNetwork(ctx, a, req.Region)
	if err != nil {
		return cloud.Instance{}, err
	}
	flavors, err := p.flavors(ctx, a, req.Region)
	if err != nil {
		return cloud.Instance{}, err
	}
	var flavor *nFlavor
	for i := range flavors {
		if flavors[i].Name == flavorName {
			flavor = &flavors[i]
		}
	}
	if flavor == nil {
		return cloud.Instance{}, invalid("size", "ovh: flavor %s is not offered in %s", flavorName, req.Region)
	}
	if _, ok := offerSize(*flavor, req.Region, nil, ""); !ok {
		return cloud.Instance{}, invalid("size", "ovh: flavor %s cannot be used (disabled, private or Windows)", flavorName)
	}
	img, err := p.resolveImage(ctx, a, req.Region, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	if opt, ok := imageOption(*img, a.sec.ProjectID); !ok || opt.Disabled {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument,
			"ovh: image %s is not a Linux image Eridian can install on (OVHcloud servers are Linux only)", req.Image).WithField("image").WithDetail("reason", apiv1.ReasonUnsupported))
	}
	// Card B11: without room for Eridian's own security groups the server
	// gets the project's default group unchanged and the same plan in its
	// own firewall (FirewallPlan shows the same choice: both read the
	// quota just before).
	hostOnly := p.groupShortfall(ctx, a, req.Region, req.Bootstrap.Roles, req.Control, req.Web) != ""
	var groups []string
	if hostOnly {
		defaults, err := p.groupsNamed(ctx, a, req.Region, DefaultGroup)
		if err != nil {
			return cloud.Instance{}, err
		}
		if len(defaults) == 0 {
			return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
				"ovh: "+req.Region+": no room for Eridian's security groups and no default group to attach; "+QuotaHelp))
		}
		groups = []string{defaults[0].ID}
		hf := hostPlan(req.Bootstrap.Roles, req.Control, req.Web)
		req.Bootstrap.HostFirewall = &hf
	} else {
		g, err := p.ensureGroups(ctx, a, req.Region, req.Bootstrap.Roles, req.Control, req.Web)
		if err != nil {
			return cloud.Instance{}, err
		}
		groups = g
	}
	if len(groups) == 0 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "ovh: no security group for the server; refusing to create it unfiltered"))
	}
	ud, err := cloud.LinuxUserData(req.Bootstrap)
	if err != nil {
		return cloud.Instance{}, err
	}
	enc := base64.StdEncoding.EncodeToString([]byte(ud))
	if len(enc) > UserDataLimit {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "ovh: first-boot data is %d bytes encoded; Nova accepts at most %d", len(enc), UserDataLimit))
	}
	if err := p.takeLock(ctx, a, req.Region, req.Token); err != nil {
		return cloud.Instance{}, err
	}
	lostKey := a.ck + "|" + req.Region + "|" + req.Token
	if s, err := p.findServer(ctx, a, req.Region, req.Token); err != nil {
		return cloud.Instance{}, err
	} else if s != nil {
		p.clearLost(lostKey)
		p.dropLock(ctx, a, req.Region, req.Token)
		return p.settle(ctx, a, req.Region, s)
	}
	if p.lostRecently(lostKey) {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "ovh: an earlier create answer for "+name+" was lost and the server is not listed yet; waiting before sending another create")
	}
	meta := map[string]string{TokenKey: req.Token}
	for k, v := range req.Tags {
		if len(k) <= 255 && len(v) <= 255 && k != TokenKey && k != FilterKey {
			meta[k] = v
		}
	}
	if req.Name != "" && len(req.Name) <= 255 {
		meta["eridian-name"] = req.Name
	}
	if hostOnly {
		meta[FilterKey] = FilterHost
	}
	sgs := make([]map[string]string, 0, len(groups))
	for _, g := range groups {
		sgs = append(sgs, map[string]string{"name": g}) // Nova resolves IDs too
	}
	body := map[string]any{"server": map[string]any{"name": name, "imageRef": img.ID, "flavorRef": flavor.ID,
		"networks": []map[string]string{{"uuid": net.id}}, "security_groups": sgs, "user_data": enc, "metadata": meta}}
	var r struct {
		Server struct {
			ID string `json:"id"`
		} `json:"server"`
	}
	err = p.do(ctx, a, svcCompute, req.Region, http.MethodPost, "/servers", nil, body, &r)
	if err != nil {
		if restapi.Status(err) == 0 || restapi.Status(err) >= 500 {
			// The answer may be lost after Nova recorded the server.
			if s, ferr := p.findServer(ctx, a, req.Region, req.Token); ferr == nil && s != nil {
				p.dropLock(ctx, a, req.Region, req.Token)
				return p.settle(ctx, a, req.Region, s)
			}
			p.markLost(lostKey)
			return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "ovh: the create answer for "+name+" was lost and the server is not listed; retrying")
		}
		cerr := classify(err, RoleCompute)
		if cloud.IsPermanent(cerr) {
			p.dropLock(ctx, a, req.Region, req.Token)
		}
		return cloud.Instance{}, cerr
	}
	p.log.Info("ovh: created server", "server", name, "id", r.Server.ID, "region", req.Region, "flavor", flavorName)
	s, err := p.waitScheduled(ctx, a, req.Region, r.Server.ID)
	if err != nil {
		return cloud.Instance{}, err
	}
	if s == nil {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "ovh: created server "+name+" not found yet")
	}
	p.dropLock(ctx, a, req.Region, req.Token)
	return p.settle(ctx, a, req.Region, s)
}

// waitScheduled reads the new server until it is placed (ACTIVE, ERROR or
// past scheduling) or CreateWait passes. A server Nova could not place
// (sold out, quota) is deleted and its fault returned as a permanent
// error.
func (p *Provider) waitScheduled(ctx context.Context, a *account, region, id string) (*nServer, error) {
	wctx, cancel := context.WithTimeout(ctx, p.opts.CreateWait)
	defer cancel()
	for {
		s, err := p.getServer(wctx, a, region, id)
		if err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return p.getServer(ctx, a, region, id)
			}
			return nil, err
		}
		if s == nil {
			return nil, nil
		}
		scheduling := s.TaskState != nil && (*s.TaskState == "scheduling" || *s.TaskState == "")
		if s.Status == "ERROR" {
			msg := "the server failed to build"
			if s.Fault != nil && s.Fault.Message != "" {
				msg = s.Fault.Message
			}
			p.log.Warn("ovh: server failed at create; deleting it", "server", s.Name, "fault", msg)
			_ = p.deleteServer(ctx, a, region, s)
			low := strings.ToLower(msg)
			switch {
			case strings.Contains(low, "no valid host"):
				return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted,
					"ovh: "+msg+": the flavor is sold out in "+region+" right now; pick another size or region (the failed server was deleted)"))
			case strings.Contains(low, "quota"):
				return nil, cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted,
					"ovh: "+msg+": "+quotaHint(msg)+" (the failed server was deleted)"))
			}
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "ovh: "+msg+" (the failed server was deleted; retrying)")
		}
		if s.Status != "BUILD" || !scheduling {
			return s, nil
		}
		if err := p.sleep(wctx, p.opts.Poll); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return s, nil
		}
	}
}

// Find returns the server created with token in region, nil if none.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, invalid("token", "ovh: token required")
	}
	if !regionRe.MatchString(region) {
		return nil, invalid("region", "ovh: %q is not a region", region)
	}
	s, err := p.findServer(ctx, a, region, token)
	if err != nil || s == nil {
		return nil, err
	}
	inst, err := p.settle(ctx, a, region, s)
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

// Get returns the server, nil once it no longer exists.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !serverIDRe.MatchString(id) {
		return nil, invalid("instance_id", "ovh: %q is not a server ID", id)
	}
	s, err := p.getServer(ctx, a, region, id)
	if err != nil || s == nil {
		return nil, err
	}
	inst, err := p.settle(ctx, a, region, s)
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

// Delete deletes the server (its local disk goes with it), then the ports
// Nova made for it if any are left, and its create lock. Eridian creates
// no volumes (the flavor's local disk is the boot disk) and no per-server
// security groups (the managed groups are shared and kept). A server that
// no longer exists succeeds.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !serverIDRe.MatchString(id) {
		return invalid("instance_id", "ovh: %q is not a server ID", id)
	}
	s, err := p.getServer(ctx, a, region, id)
	if err != nil || s == nil {
		return err
	}
	return p.deleteServer(ctx, a, region, s)
}

func (p *Provider) deleteServer(ctx context.Context, a *account, region string, s *nServer) error {
	ports, err := p.serverPorts(ctx, a, region, s.ID)
	if err != nil {
		return err
	}
	err = p.do(ctx, a, svcCompute, region, http.MethodDelete, "/servers/"+s.ID, nil, nil, nil)
	if err != nil && restapi.Status(err) != http.StatusNotFound {
		return classify(err, RoleCompute)
	}
	wctx, cancel := context.WithTimeout(ctx, p.opts.CreateWait)
	defer cancel()
	for {
		cur, err := p.getServer(wctx, a, region, s.ID)
		if err == nil && cur == nil {
			break
		}
		if err := p.sleep(wctx, p.opts.Poll); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return apiv1.NewError(apiv1.CodeUnavailable, "ovh: server "+s.ID+" is still being deleted")
		}
	}
	for _, pt := range ports {
		if pt.DeviceID != s.ID || !strings.HasPrefix(pt.DeviceOwner, "compute:") && pt.DeviceOwner != "" {
			continue
		}
		err := p.do(ctx, a, svcNetwork, region, http.MethodDelete, "/ports/"+pt.ID, nil, nil, nil)
		switch {
		case err == nil:
			p.log.Info("ovh: deleted a port left behind by the server", "port", pt.ID, "server", s.ID)
		case restapi.Status(err) == http.StatusNotFound: // Nova deleted it (the normal case)
		default:
			return classify(err, RoleNetwork)
		}
	}
	if tok := s.Metadata[TokenKey]; tok != "" {
		p.dropLock(ctx, a, region, tok)
	}
	p.forget(a, "filtered|"+s.ID)
	p.log.Info("ovh: deleted server", "id", s.ID, "region", region)
	return nil
}

// ---- console host keys ----

// HostKeys reads the server's console log (Nova os-getConsoleOutput) and
// returns the fingerprints its first-boot script printed, nil while none
// are printed yet.
func (p *Provider) HostKeys(ctx context.Context, cred cloud.Credential, region, id string) ([]string, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !serverIDRe.MatchString(id) {
		return nil, invalid("instance_id", "ovh: %q is not a server ID", id)
	}
	var r struct {
		Output string `json:"output"`
	}
	err = p.do(ctx, a, svcCompute, region, http.MethodPost, "/servers/"+id+"/action", nil,
		map[string]any{"os-getConsoleOutput": map[string]any{"length": 2000}}, &r)
	if err != nil {
		return nil, classify(err, RoleCompute)
	}
	return cloud.ParseHostKeys(r.Output), nil
}
