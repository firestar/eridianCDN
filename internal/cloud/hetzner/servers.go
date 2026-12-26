package hetzner

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// ---- API shapes ----

type hAction struct {
	ID       int64  `json:"id"`
	Command  string `json:"command"`
	Status   string `json:"status"` // running, success, error
	Progress int    `json:"progress"`
	Error    *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type hServer struct {
	ID         int64                 `json:"id"`
	Name       string                `json:"name"`
	Status     string                `json:"status"`
	Labels     map[string]string     `json:"labels"`
	Location   struct{ Name string } `json:"location"`
	ServerType struct{ Name string } `json:"server_type"`
	PublicNet  struct {
		IPv4 *struct {
			ID      int64  `json:"id"`
			IP      string `json:"ip"`
			Blocked bool   `json:"blocked"`
		} `json:"ipv4"`
		IPv6 *struct {
			ID int64  `json:"id"`
			IP string `json:"ip"` // a /64 network
		} `json:"ipv6"`
		Firewalls []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"` // applied, pending
		} `json:"firewalls"`
	} `json:"public_net"`
	PrivateNet []struct {
		IP string `json:"ip"`
	} `json:"private_net"`
}

type hPrimaryIP struct {
	ID         int64  `json:"id"`
	Type       string `json:"type"`
	IP         string `json:"ip"`
	AutoDelete bool   `json:"auto_delete"`
	AssigneeID *int64 `json:"assignee_id"`
}

// createBody is POST /servers. ssh_keys holds the no-login key so Hetzner
// generates no root password; start_after_create is false so the server
// stays off until its firewalls are applied.
type createBody struct {
	Name             string            `json:"name"`
	Location         string            `json:"location"`
	ServerType       string            `json:"server_type"`
	Image            string            `json:"image"`
	StartAfterCreate bool              `json:"start_after_create"`
	SSHKeys          []int64           `json:"ssh_keys"`
	UserData         string            `json:"user_data"`
	Labels           map[string]string `json:"labels"`
	Firewalls        []firewallRef     `json:"firewalls"`
	PublicNet        publicNet         `json:"public_net"`
}

type firewallRef struct {
	Firewall int64 `json:"firewall"`
}

type publicNet struct {
	EnableIPv4 bool `json:"enable_ipv4"`
	EnableIPv6 bool `json:"enable_ipv6"`
}

// ---- actions ----

// errActionRunning: the action did not finish within ActionTimeout.
type actionRunning struct{ id int64 }

func (e actionRunning) Error() string {
	return "action " + strconv.FormatInt(e.id, 10) + " still running"
}

// waitAction polls an action until it succeeds or fails, bounded by
// ActionTimeout (actionRunning when it is still running).
func (p *Provider) waitAction(ctx context.Context, a *account, act hAction) error {
	wctx, cancel := context.WithTimeout(ctx, p.opts.ActionTimeout)
	defer cancel()
	for act.Status == "running" || act.Status == "" {
		if act.ID == 0 {
			return nil
		}
		if err := p.sleep(wctx, p.opts.ActionPoll); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return actionRunning{act.ID}
		}
		var r struct {
			Action hAction `json:"action"`
		}
		if err := a.c.Do(wctx, http.MethodGet, "/actions/"+strconv.FormatInt(act.ID, 10), nil, nil, &r); err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return actionRunning{act.ID}
			}
			return classify(err)
		}
		act = r.Action
	}
	if act.Status == "error" {
		code, msg := "", "failed"
		if act.Error != nil {
			code, msg = act.Error.Code, act.Error.Message
		}
		e := apiv1.Errorf(apiv1.CodeUnavailable, "hetzner action %s %d: %s: %s", act.Command, act.ID, code, msg).WithDetail("hetzner_code", code)
		switch code {
		case "resource_limit_exceeded", "resource_unavailable":
			e.Code = apiv1.CodeResourceExhausted
			return cloud.Permanent(e)
		}
		return e
	}
	return nil
}

// ---- no-login SSH key ----

// noLoginKey returns the project's no-login SSH key, creating it when
// missing. With write, an existing key's labels are written back (the
// Validate write check). The key's private half is discarded at once.
func (p *Provider) noLoginKey(ctx context.Context, a *account, write bool) (int64, error) {
	if !write {
		if id, ok := p.cached(a, "sshkey"); ok {
			return id, nil
		}
	}
	type hKey struct {
		ID     int64             `json:"id"`
		Labels map[string]string `json:"labels"`
	}
	find := func() (*hKey, error) {
		var r struct {
			SSHKeys []hKey `json:"ssh_keys"`
		}
		if err := a.c.Do(ctx, http.MethodGet, "/ssh_keys", url.Values{"name": {NoLoginKeyName}}, nil, &r); err != nil {
			return nil, classify(err)
		}
		if len(r.SSHKeys) == 0 {
			return nil, nil
		}
		return &r.SSHKeys[0], nil
	}
	k, err := find()
	if err != nil {
		return 0, err
	}
	labels := map[string]string{ManagedLabel: "true"}
	if k != nil {
		if write {
			if k.Labels != nil {
				labels = maps.Clone(k.Labels)
				labels[ManagedLabel] = "true"
			}
			if err := a.c.Do(ctx, http.MethodPut, "/ssh_keys/"+strconv.FormatInt(k.ID, 10), nil, map[string]any{"labels": labels}, nil); err != nil {
				return 0, classify(err)
			}
		}
		p.remember(a, "sshkey", k.ID)
		return k.ID, nil
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader) // the private key is dropped here
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeInternal, err, "make the no-login key")
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeInternal, err, "make the no-login key")
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " eridian-no-root-login"
	var r struct {
		SSHKey hKey `json:"ssh_key"`
	}
	err = a.c.Do(ctx, http.MethodPost, "/ssh_keys", nil, map[string]any{"name": NoLoginKeyName, "public_key": line, "labels": labels}, &r)
	if hcode(err) == "uniqueness_error" { // made concurrently
		if k, ferr := find(); ferr == nil && k != nil {
			p.remember(a, "sshkey", k.ID)
			return k.ID, nil
		}
	}
	if err != nil {
		return 0, classify(err)
	}
	p.log.Info("hetzner: created the no-login SSH key", "key", NoLoginKeyName)
	p.remember(a, "sshkey", r.SSHKey.ID)
	return r.SSHKey.ID, nil
}

// ---- servers ----

var serverTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var serverIDRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// sizeType accepts "cx22" and the v1 catalog form "cx22@fsn1".
func sizeType(size, region string) (string, bool) {
	t, loc, found := strings.Cut(size, "@")
	if found && loc != region {
		return "", false
	}
	return t, serverTypeRe.MatchString(t)
}

func (s hServer) instance() cloud.Instance {
	inst := cloud.Instance{ID: strconv.FormatInt(s.ID, 10), OS: "linux"}
	if s.PublicNet.IPv4 != nil && s.PublicNet.IPv4.IP != "" {
		inst.Address, inst.Public = s.PublicNet.IPv4.IP, true
	} else if s.PublicNet.IPv6 != nil && s.PublicNet.IPv6.IP != "" {
		// The server uses <network>::1 of its /64.
		if pfx, err := netip.ParsePrefix(s.PublicNet.IPv6.IP); err == nil {
			inst.Address, inst.Public = pfx.Masked().Addr().Next().String(), true
		}
	} else if len(s.PrivateNet) > 0 {
		inst.Address = s.PrivateNet[0].IP
	}
	switch s.Status {
	case "running":
		inst.State = cloud.InstanceRunning
	case "off":
		inst.State = cloud.InstanceTerminated
		if s.Labels[HeldLabel] != "" {
			inst.State = cloud.InstancePending // created off, waiting for its firewalls
		}
	case "stopping", "deleting":
		inst.State = cloud.InstanceTerminated
	default: // initializing, starting, migrating, rebuilding, unknown
		inst.State = cloud.InstancePending
	}
	return inst
}

func (p *Provider) getServer(ctx context.Context, a *account, id string) (*hServer, error) {
	var r struct {
		Server hServer `json:"server"`
	}
	err := a.c.Do(ctx, http.MethodGet, "/servers/"+id, nil, nil, &r)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err)
	}
	return &r.Server, nil
}

// findServer returns the server created with token: by its token label,
// else by its token-derived name (carrying the label), nil if none.
func (p *Provider) findServer(ctx context.Context, a *account, token string) (*hServer, error) {
	want := labelValue(token)
	found, err := p.listServers(ctx, a, url.Values{"label_selector": {TokenLabel + "==" + want}})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		if found, err = p.listServers(ctx, a, url.Values{"name": {serverName(token)}}); err != nil {
			return nil, err
		}
	}
	found = slices.DeleteFunc(found, func(s hServer) bool { return s.Labels[TokenLabel] != want })
	if len(found) == 0 {
		return nil, nil
	}
	slices.SortFunc(found, func(x, y hServer) int { return cmp.Compare(x.ID, y.ID) })
	if len(found) > 1 {
		p.log.Warn("hetzner: several servers carry one token; using the oldest", "token", want, "count", len(found))
	}
	return &found[0], nil
}

func (p *Provider) listServers(ctx context.Context, a *account, q url.Values) ([]hServer, error) {
	var r struct {
		Servers []hServer `json:"servers"`
	}
	if err := a.c.Do(ctx, http.MethodGet, "/servers", q, nil, &r); err != nil {
		return nil, classify(err)
	}
	return r.Servers, nil
}

// serverNamed returns the server called name, whoever made it.
func (p *Provider) serverNamed(ctx context.Context, a *account, name string) (*hServer, error) {
	list, err := p.listServers(ctx, a, url.Values{"name": {name}})
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// release powers on a held server once every firewall on its public
// interface is applied, then removes the held label. A held server
// without any firewall is never started.
func (p *Provider) release(ctx context.Context, a *account, s *hServer) (*hServer, error) {
	if s.Labels[HeldLabel] == "" {
		return s, nil
	}
	id := strconv.FormatInt(s.ID, 10)
	switch s.Status {
	case "off":
		if len(s.PublicNet.Firewalls) == 0 {
			return nil, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"hetzner: server %s has no firewall on its public interface; it is left powered off (delete it, Eridian creates a new one)", s.Name))
		}
		for _, fw := range s.PublicNet.Firewalls {
			if fw.Status != "applied" {
				return s, nil // pending: still off, asked again on the next Get
			}
		}
		var r struct {
			Action hAction `json:"action"`
		}
		if err := a.c.Do(ctx, http.MethodPost, "/servers/"+id+"/actions/poweron", nil, nil, &r); hcode(err) == "locked" || restapi.Status(err) == http.StatusLocked {
			return s, nil // another action runs: still off and held, powered on on the next Get
		} else if err != nil {
			return nil, classify(err)
		}
		p.log.Info("hetzner: firewalls applied; powering on", "server", s.Name, "id", s.ID)
		s.Status = "starting"
	case "initializing":
		return s, nil
	}
	labels := maps.Clone(s.Labels)
	delete(labels, HeldLabel)
	if err := a.c.Do(ctx, http.MethodPut, "/servers/"+id, nil, map[string]any{"labels": labels}, nil); err != nil {
		// Powered on already; the label is removed on a later call.
		p.log.Info("hetzner: could not clear the held label", "server", s.Name, "err", cloud.ErrorMessage(classify(err)))
		return s, nil
	}
	s.Labels = labels
	return s, nil
}

// Create creates one server, idempotent by req.Token: the token's server is
// looked up first (label, then name); the server name derives from the
// token and is unique per project, so a lost response, a retry or a
// concurrent call can never make a second server (the second POST gets
// 409 uniqueness_error and the first server is returned). The server is
// created powered off with the managed firewalls and powered on once they
// are applied.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	typ, typOK := sizeType(req.Size, req.Region)
	name := serverName(req.Token)
	switch {
	case req.Token == "" || name == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "hetzner: idempotency token required"))
	case !locRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "hetzner: %q is not a location", req.Region)
	case !typOK:
		return cloud.Instance{}, invalid("size", "hetzner: %q is not a server type", req.Size)
	case req.Network != "" && req.Network != Network:
		return cloud.Instance{}, invalid("network", "hetzner: network %q is not offered (only %q)", req.Network, Network)
	case strings.TrimSpace(req.Image) == "":
		return cloud.Instance{}, invalid("image", "hetzner: image required")
	}
	if s, err := p.findServer(ctx, a, req.Token); err != nil {
		return cloud.Instance{}, err
	} else if s != nil {
		return p.settle(ctx, a, s)
	}
	if len(req.Control.Sources) == 0 {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"hetzner: the controller's egress address is required to open SSH and the control listener to it"))
	}
	img, err := p.resolveImage(ctx, a, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	if opt, ok := imageOption(*img); !ok || opt.Disabled {
		return cloud.Instance{}, invalid("image", "hetzner: image %s is not a Linux image Eridian can install on", req.Image)
	}
	ud, err := cloud.LinuxUserData(req.Bootstrap)
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(ud) > UserDataLimit {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "hetzner: first-boot data is %d bytes; Hetzner accepts at most 32 KiB", len(ud)))
	}
	fws, err := p.ensureFirewalls(ctx, a, req.Bootstrap.Roles, req.Control, req.Web)
	if err != nil {
		return cloud.Instance{}, err
	}
	key, err := p.noLoginKey(ctx, a, false)
	if err != nil {
		return cloud.Instance{}, err
	}
	labels := map[string]string{TokenLabel: labelValue(req.Token), HeldLabel: "true"}
	for k, v := range req.Tags {
		labels[labelKey(k)] = labelValue(v)
	}
	if req.Name != "" {
		labels["eridian-name"] = labelValue(req.Name)
	}
	body := createBody{Name: name, Location: req.Region, ServerType: typ, Image: strconv.FormatInt(img.ID, 10), StartAfterCreate: false,
		SSHKeys: []int64{key}, UserData: ud, Labels: labels, PublicNet: publicNet{EnableIPv4: true, EnableIPv6: true}}
	for _, id := range fws {
		body.Firewalls = append(body.Firewalls, firewallRef{Firewall: id})
	}
	var r struct {
		Server hServer `json:"server"`
		Action hAction `json:"action"`
	}
	err = a.c.Do(ctx, http.MethodPost, "/servers", nil, body, &r)
	if hcode(err) == "uniqueness_error" || restapi.Status(err) == http.StatusConflict {
		// The token's server exists (a lost response, a retry or a
		// concurrent call): return it rather than creating another.
		s, ferr := p.findServer(ctx, a, req.Token)
		switch {
		case ferr != nil:
			return cloud.Instance{}, ferr
		case s == nil:
			if other, oerr := p.serverNamed(ctx, a, name); oerr == nil && other != nil {
				return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition,
					"hetzner: server name %s is taken by a server Eridian did not create (no %s label); rename or delete it", name, TokenLabel))
			}
			// Not listed yet: the next attempt finds it.
			return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "hetzner: server "+name+" exists but is not listed yet; retrying")
		}
		return p.settle(ctx, a, s)
	}
	if err != nil && (restapi.Status(err) == 0 || restapi.Status(err) >= 500) {
		// Card B7: the answer may be lost after Hetzner created the
		// server (broken connection, gateway timeout). Look it up by its
		// token before failing the attempt, as the other budget adapters
		// do; the name is unique, so a later POST could not add a second.
		for i := 0; i < 3; i++ {
			if s, ferr := p.findServer(ctx, a, req.Token); ferr == nil && s != nil {
				p.log.Info("hetzner: create answer lost; found the token's server", "server", name, "id", s.ID)
				return p.settle(ctx, a, s)
			}
			if serr := p.sleep(ctx, p.opts.ActionPoll); serr != nil {
				break
			}
		}
	}
	if err != nil {
		if apiv1.CodeOf(classify(err)) == apiv1.CodeFailedPrecondition {
			p.forgetAll(a)
		}
		return cloud.Instance{}, classify(err)
	}
	if werr := p.waitAction(ctx, a, r.Action); werr != nil {
		if _, running := werr.(actionRunning); !running {
			return cloud.Instance{}, werr
		}
	}
	s, err := p.getServer(ctx, a, strconv.FormatInt(r.Server.ID, 10))
	if err != nil {
		return cloud.Instance{}, err
	}
	if s == nil {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "hetzner: created server "+name+" not found yet")
	}
	p.log.Info("hetzner: created server", "server", name, "id", s.ID, "location", req.Region, "type", typ)
	return p.settle(ctx, a, s)
}

// settle releases a held server and describes it.
func (p *Provider) settle(ctx context.Context, a *account, s *hServer) (cloud.Instance, error) {
	s, err := p.release(ctx, a, s)
	if err != nil {
		return cloud.Instance{}, err
	}
	return s.instance(), nil
}

func (p *Provider) forgetAll(a *account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.cache {
		if strings.HasPrefix(k, a.ck+"|") {
			delete(p.cache, k)
		}
	}
}

// Find returns the server created with token, nil if none. Hetzner names
// are unique per project, not per location, so region does not narrow it.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, invalid("token", "hetzner: token required")
	}
	s, err := p.findServer(ctx, a, token)
	if err != nil || s == nil {
		return nil, err
	}
	inst, err := p.settle(ctx, a, s)
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

// Get returns the server, nil once it no longer exists; a held server is
// powered on here once its firewalls are applied.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !serverIDRe.MatchString(id) {
		return nil, invalid("instance_id", "hetzner: %q is not a server ID", id)
	}
	s, err := p.getServer(ctx, a, id)
	if err != nil || s == nil {
		return nil, err
	}
	inst, err := p.settle(ctx, a, s)
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

// Delete deletes the server (its local disk goes with it) and the primary
// IPs Hetzner created for it: auto-created primary IPs have auto_delete set
// and go with the server; any that are left unassigned with auto_delete
// set are deleted here. A primary IP with auto_delete off (an operator's
// fixed address) is kept. Managed firewalls are shared and kept. A server
// that no longer exists succeeds.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !serverIDRe.MatchString(id) {
		return invalid("instance_id", "hetzner: %q is not a server ID", id)
	}
	s, err := p.getServer(ctx, a, id)
	if err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	var ips []int64
	if s.PublicNet.IPv4 != nil && s.PublicNet.IPv4.ID > 0 {
		ips = append(ips, s.PublicNet.IPv4.ID)
	}
	if s.PublicNet.IPv6 != nil && s.PublicNet.IPv6.ID > 0 {
		ips = append(ips, s.PublicNet.IPv6.ID)
	}
	if s.Status != "deleting" {
		var r struct {
			Action hAction `json:"action"`
		}
		err = a.c.Do(ctx, http.MethodDelete, "/servers/"+id, nil, nil, &r)
		if restapi.Status(err) == http.StatusNotFound {
			return p.deletePrimaryIPs(ctx, a, ips)
		}
		if err != nil {
			return classify(err)
		}
		if werr := p.waitAction(ctx, a, r.Action); werr != nil {
			if _, running := werr.(actionRunning); running {
				return apiv1.NewError(apiv1.CodeUnavailable, "hetzner: deletion of server "+id+" still in progress")
			}
			return werr
		}
	}
	if s, err := p.getServer(ctx, a, id); err != nil {
		return err
	} else if s != nil {
		return apiv1.NewError(apiv1.CodeUnavailable, "hetzner: server "+id+" is still being deleted")
	}
	p.log.Info("hetzner: deleted server", "id", id)
	return p.deletePrimaryIPs(ctx, a, ips)
}

// deletePrimaryIPs removes the server's former primary IPs that Hetzner
// should have deleted with it (auto_delete) but did not; others are kept.
func (p *Provider) deletePrimaryIPs(ctx context.Context, a *account, ids []int64) error {
	for _, id := range ids {
		sid := strconv.FormatInt(id, 10)
		var r struct {
			PrimaryIP hPrimaryIP `json:"primary_ip"`
		}
		err := a.c.Do(ctx, http.MethodGet, "/primary_ips/"+sid, nil, nil, &r)
		if restapi.Status(err) == http.StatusNotFound {
			continue
		}
		if err != nil {
			return classify(err)
		}
		ip := r.PrimaryIP
		switch {
		case !ip.AutoDelete:
			p.log.Info("hetzner: kept primary IP (auto_delete off: a fixed address)", "primary_ip", id, "ip", ip.IP)
			continue
		case ip.AssigneeID != nil && *ip.AssigneeID != 0:
			continue // assigned elsewhere meanwhile
		}
		if err := a.c.Do(ctx, http.MethodDelete, "/primary_ips/"+sid, nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			return classify(err)
		}
		p.log.Info("hetzner: deleted leftover primary IP", "primary_ip", id)
	}
	return nil
}
