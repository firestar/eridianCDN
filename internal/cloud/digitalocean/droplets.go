package digitalocean

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Idempotency (contract: never two servers for one token). DigitalOcean's
// POST /v2/droplets takes no idempotency key or client token, and two
// Droplets may share a name; nothing on the provider side stops a second
// Droplet. The adapter therefore:
//
//  1. serializes Create calls for one token inside this process (the engine
//     runs one controller, so concurrent calls for a token meet here);
//  2. before creating, looks for a Droplet carrying the token tag
//     (GET /v2/droplets?tag_name=eridian-token:<token>) and, because the tag
//     index is not documented as immediately consistent, also for one with
//     the Droplet's name that carries the tag (?name=);
//  3. after an answer that may have been lost (network error, 5xx) looks
//     again before reporting a retryable failure, so the engine's retry finds
//     the Droplet;
//  4. after creating, lists the token tag again and deletes every Droplet
//     with the tag but the oldest (lowest ID), and Find returns the oldest:
//     should two exist anyway (a second controller with the same database),
//     one survives.

type doDroplet struct {
	ID     int      `json:"id"`
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Tags   []string `json:"tags"`
	Region struct {
		Slug string `json:"slug"`
	} `json:"region"`
	Networks struct {
		V4 []struct {
			IP   string `json:"ip_address"`
			Type string `json:"type"`
		} `json:"v4"`
		V6 []struct {
			IP   string `json:"ip_address"`
			Type string `json:"type"`
		} `json:"v6"`
	} `json:"networks"`
}

func (d doDroplet) publicV4() string {
	for _, n := range d.Networks.V4 {
		if n.Type == "public" {
			return n.IP
		}
	}
	return ""
}

func (d doDroplet) instance() cloud.Instance {
	inst := cloud.Instance{ID: strconv.Itoa(d.ID), OS: "linux"}
	if ip := d.publicV4(); ip != "" {
		inst.Address, inst.Public = ip, true
	} else {
		for _, n := range d.Networks.V4 {
			if n.Type == "private" {
				inst.Address = n.IP
				break
			}
		}
	}
	switch d.Status {
	case "new", "":
		inst.State = cloud.InstancePending
	case "active":
		inst.State = cloud.InstanceRunning
	default: // off, archive
		inst.State = cloud.InstanceTerminated
	}
	return inst
}

// droplet reads one Droplet (nil when it does not exist).
func (p *Provider) droplet(ctx context.Context, a *account, id string) (*doDroplet, error) {
	var out struct {
		Droplet doDroplet `json:"droplet"`
	}
	err := a.c.Do(ctx, http.MethodGet, "/droplets/"+id, nil, nil, &out)
	if restapi.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out.Droplet, nil
}

func (p *Provider) listDroplets(ctx context.Context, a *account, q url.Values) ([]doDroplet, error) {
	type page struct {
		Droplets []doDroplet `json:"droplets"`
		Links    links       `json:"links"`
	}
	var out []doDroplet
	err := list(ctx, a, "/droplets", q, func(r *page) *links { return &r.Links }, func(r *page) { out = append(out, r.Droplets...) })
	return out, err
}

// tokenDroplets are the Droplets in region carrying tag, oldest first;
// with name set, Droplets of that name carrying the tag are added.
func (p *Provider) tokenDroplets(ctx context.Context, a *account, region, tag, name string) ([]doDroplet, error) {
	byTag, err := p.listDroplets(ctx, a, url.Values{"tag_name": {tag}})
	if err != nil {
		return nil, err
	}
	if name != "" {
		byName, err := p.listDroplets(ctx, a, url.Values{"name": {name}})
		if err != nil {
			return nil, err
		}
		byTag = append(byTag, byName...)
	}
	var out []doDroplet
	for _, d := range byTag {
		if d.Region.Slug == region && slices.Contains(d.Tags, tag) && !slices.ContainsFunc(out, func(o doDroplet) bool { return o.ID == d.ID }) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(x, y doDroplet) int { return x.ID - y.ID })
	return out, nil
}

func (p *Provider) createLock(key string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.creates[key]
	if !ok {
		l = &sync.Mutex{}
		p.creates[key] = l
	}
	return l
}

// lockoutKey returns the ID of the team's no-password SSH key, uploading
// it once (a fresh ed25519 public key; the private key is discarded at
// once, so the key lets nobody in). With an SSH key DigitalOcean sets no
// root password and mails none.
func (p *Provider) lockoutKey(ctx context.Context, a *account) (int, error) {
	p.setup.Lock()
	defer p.setup.Unlock()
	p.mu.Lock()
	id, ok := p.lockout[a.ck]
	p.mu.Unlock()
	if ok {
		return id, nil
	}
	type page struct {
		Keys []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"ssh_keys"`
		Links links `json:"links"`
	}
	err := list(ctx, a, "/account/keys", nil, func(r *page) *links { return &r.Links }, func(r *page) {
		for _, k := range r.Keys {
			if k.Name == LockoutKeyName && id == 0 {
				id = k.ID
			}
		}
	})
	if err != nil {
		return 0, classify(err)
	}
	if id == 0 {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return 0, apiv1.NewError(apiv1.CodeInternal, "digitalocean: generate the no-password key: "+err.Error())
		}
		sp, err := ssh.NewPublicKey(pub)
		if err != nil {
			return 0, apiv1.NewError(apiv1.CodeInternal, "digitalocean: encode the no-password key: "+err.Error())
		}
		line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " eridian-no-password-login"
		var out struct {
			Key struct {
				ID int `json:"id"`
			} `json:"ssh_key"`
		}
		if err := a.c.Do(ctx, http.MethodPost, "/account/keys", nil, map[string]string{"name": LockoutKeyName, "public_key": line}, &out); err != nil {
			return 0, classify(err)
		}
		id = out.Key.ID
		p.log.Info("digitalocean: uploaded the no-password SSH key (its private key was never kept)", "key_id", id)
	}
	p.mu.Lock()
	p.lockout[a.ck] = id
	p.mu.Unlock()
	return id, nil
}

// requestTags are the Droplet's tags: firewall tags, the token tag and the
// engine's tags as key:value.
func requestTags(req cloud.CreateRequest) []string {
	tags := dropletTags(req.Bootstrap.Roles, req.Web)
	tags = append(tags, tokenTag(req.Token))
	keys := make([]string, 0, len(req.Tags))
	for k := range req.Tags {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		tags = append(tags, tagValue(k)+":"+tagValue(req.Tags[k]))
	}
	return tags
}

// ownLabelTag reports whether t is a per-server or per-provision label tag
// (eridian-server:<name>, eridian-provision:<id>): Delete removes it once
// no other Droplet carries it. The account tag is shared and kept.
func ownLabelTag(t string) bool {
	return strings.HasPrefix(t, "eridian-server:") || strings.HasPrefix(t, "eridian-provision:")
}

func imageRef(ref string) any {
	if idRe.MatchString(ref) {
		n, _ := strconv.Atoi(ref)
		return n
	}
	return ref
}

// Create makes one Linux Droplet (see the package and idempotency
// comments): firewalls and tags first, the no-password SSH key, IPv6 on,
// the first-boot script as user data, the token tag.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	switch {
	case req.Token == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "digitalocean: idempotency token required"))
	case !regionRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "digitalocean: %q is not a region slug", req.Region)
	case !slugRe.MatchString(req.Size):
		return cloud.Instance{}, invalid("size", "digitalocean: %q is not a size slug", req.Size)
	case req.Network != DefaultNetwork && !uuidRe.MatchString(req.Network):
		return cloud.Instance{}, invalid("network", "digitalocean: %q is not a VPC (default or a VPC ID)", req.Network)
	case len(req.Control.Sources) == 0:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"digitalocean: the controller's egress address is required to let it in over SSH"))
	}
	img, err := p.getImage(ctx, a, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	opt := imageOption(img, req.Image)
	switch {
	case !slices.Contains(img.Regions, req.Region):
		return cloud.Instance{}, invalid("image", "digitalocean: image %s is not available in %s", req.Image, req.Region)
	case opt.Disabled:
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "digitalocean: image %s cannot be used: %s", req.Image, opt.Detail).
			WithField("image").WithDetail("reason", apiv1.ReasonUnsupported))
	}
	userData, err := cloud.LinuxUserData(req.Bootstrap)
	if err != nil {
		return cloud.Instance{}, err
	}
	if len(userData) > MaxUserData {
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, "digitalocean: the first-boot script exceeds the 64 KiB user data limit"))
	}
	lock := p.createLock(a.ck + "|" + req.Token)
	lock.Lock()
	defer lock.Unlock()

	tag, name := tokenTag(req.Token), dropletName(req.Name, req.Token)
	found, err := p.tokenDroplets(ctx, a, req.Region, tag, name)
	if err != nil {
		return cloud.Instance{}, classify(err)
	}
	if len(found) > 0 {
		return p.keepOldest(ctx, a, req.Token, found)
	}
	if err := p.ensureFirewalls(ctx, a, wants(req.Bootstrap.Roles, req.Control, req.Web)); err != nil {
		return cloud.Instance{}, err
	}
	keyID, err := p.lockoutKey(ctx, a)
	if err != nil {
		return cloud.Instance{}, err
	}
	body := map[string]any{"name": name, "region": req.Region, "size": req.Size, "image": imageRef(req.Image),
		"ssh_keys": []int{keyID}, "ipv6": true, "monitoring": false, "backups": false, "tags": requestTags(req), "user_data": userData}
	if req.Network != DefaultNetwork {
		body["vpc_uuid"] = req.Network
	}
	var out struct {
		Droplet doDroplet `json:"droplet"`
	}
	if err := a.c.Do(ctx, http.MethodPost, "/droplets", nil, body, &out); err != nil {
		if st := restapi.Status(err); st == 0 || st >= 500 {
			// The request may have created the Droplet: look again.
			if again, lerr := p.tokenDroplets(ctx, a, req.Region, tag, name); lerr == nil && len(again) > 0 {
				return p.keepOldest(ctx, a, req.Token, again)
			}
		}
		return cloud.Instance{}, classify(err)
	}
	all, err := p.tokenDroplets(ctx, a, req.Region, tag, "")
	if err != nil || len(all) == 0 {
		if err != nil {
			p.log.Warn("digitalocean: could not check for duplicate Droplets", "token", req.Token, "error", cloud.ErrorMessage(classify(err)))
		}
		return out.Droplet.instance(), nil
	}
	return p.keepOldest(ctx, a, req.Token, all)
}

// keepOldest deletes every Droplet of one token but the oldest (lowest
// ID) and returns that one.
func (p *Provider) keepOldest(ctx context.Context, a *account, token string, all []doDroplet) (cloud.Instance, error) {
	keep := all[0]
	for _, d := range all[1:] {
		p.log.Warn("digitalocean: deleting a duplicate Droplet for one token", "token", token, "droplet", d.ID, "kept", keep.ID)
		if err := a.c.Do(ctx, http.MethodDelete, "/droplets/"+strconv.Itoa(d.ID), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			return cloud.Instance{}, classify(err)
		}
	}
	return keep.instance(), nil
}

// Find returns the oldest Droplet created with token in region.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !regionRe.MatchString(region) || token == "" {
		return nil, invalid("region", "digitalocean: %q is not a region slug", region)
	}
	found, err := p.tokenDroplets(ctx, a, region, tokenTag(token), "")
	if err != nil {
		return nil, classify(err)
	}
	if len(found) == 0 {
		return nil, nil
	}
	inst := found[0].instance()
	return &inst, nil
}

// Get returns the Droplet, nil once it no longer exists.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !idRe.MatchString(id) {
		return nil, invalid("instance_id", "digitalocean: %q is not a Droplet ID", id)
	}
	d, err := p.droplet(ctx, a, id)
	if err != nil || d == nil {
		return nil, classify(err)
	}
	inst := d.instance()
	return &inst, nil
}

// Delete deletes the Droplet (its plan disk goes with it) and then its own
// tags: the token tag, and the eridian-server:/eridian-provision: label
// tags once no other Droplet carries them (card B8: DigitalOcean keeps a
// tag after its last Droplet is gone, so every deleted server used to
// leave two tags behind). Firewalls, the shared role tags, the account
// tag and the no-password key are kept for the others. A Droplet that no
// longer exists succeeds.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !idRe.MatchString(id) {
		return invalid("instance_id", "digitalocean: %q is not a Droplet ID", id)
	}
	d, err := p.droplet(ctx, a, id)
	if err != nil {
		return classify(err)
	}
	if d == nil {
		return nil
	}
	if err := a.c.Do(ctx, http.MethodDelete, "/droplets/"+id, nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
		return classify(err)
	}
	for _, t := range d.Tags {
		if !strings.HasPrefix(t, TokenTagPrefix) && !ownLabelTag(t) {
			continue
		}
		if ownLabelTag(t) {
			others, err := p.listDroplets(ctx, a, url.Values{"tag_name": {t}, "per_page": {"200"}})
			if err != nil {
				p.log.Warn("digitalocean: could not check who else carries the tag; kept", "tag", t, "error", cloud.ErrorMessage(classify(err)))
				continue
			}
			if slices.ContainsFunc(others, func(o doDroplet) bool { return strconv.Itoa(o.ID) != id }) {
				continue
			}
		}
		if err := a.c.Do(ctx, http.MethodDelete, "/tags/"+url.PathEscape(t), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			// Tags cost nothing; the Droplet is gone, so the deletion
			// succeeded. Say so for operators.
			p.log.Warn("digitalocean: could not delete the server's tag", "tag", t, "error", cloud.ErrorMessage(classify(err)))
		}
	}
	return nil
}
