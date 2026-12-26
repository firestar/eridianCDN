package linode

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"math/big"
	"net"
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

// Interface generations of POST /linode/instances.
const (
	GenerationLegacy = "legacy_config"
	GenerationLinode = "linode"
)

// MaxUserData is the documented limit of metadata.user_data
// ("Unencoded data can't exceed 65535 bytes when encoded"): the adapter
// keeps the base64 text itself within it.
const MaxUserData = 65535

// Label rules of a Linode (Create a Linode): 3-64 characters, begins and
// ends with a letter or digit, only letters, digits, -, _ and ., no --, __
// or .. in a row.
var (
	labelRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{1,62}[A-Za-z0-9]$`)
	labelBad  = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	labelRuns = regexp.MustCompile(`--+|__+|\.\.+`)
	typeRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,63}$`)
)

// ValidLabel reports whether s follows the Linode label rules.
func ValidLabel(s string) bool { return labelRe.MatchString(s) && !labelRuns.MatchString(s) }

// Label is the label of the server named name created for token: the
// name made valid plus 8 hex digits of the token, so two provisions with
// the same names never collide.
func Label(name, token string) string {
	s := labelBad.ReplaceAllString(name, "-")
	s = labelRuns.ReplaceAllStringFunc(s, func(r string) string { return r[:1] })
	s = strings.Trim(s, "-_.")
	if len(s) > 55 {
		s = strings.TrimRight(s[:55], "-_.")
	}
	suffix := tokenHash(token)[:8]
	if s == "" {
		return "eridian-" + suffix
	}
	return s + "-" + suffix
}

// lInstance is a Linode as the API returns it.
type lInstance struct {
	ID                  int      `json:"id"`
	Label               string   `json:"label"`
	Region              string   `json:"region"`
	Type                string   `json:"type"`
	Image               string   `json:"image"`
	Status              string   `json:"status"`
	IPv4                []string `json:"ipv4"`
	IPv6                string   `json:"ipv6"`
	Tags                []string `json:"tags"`
	InterfaceGeneration string   `json:"interface_generation"`
}

// state maps the Linode status.
func (l lInstance) state() cloud.InstanceState {
	switch l.Status {
	case "running":
		return cloud.InstanceRunning
	case "deleting":
		return cloud.InstanceTerminated
	}
	// provisioning, booting, offline (booted: true starts it), rebooting,
	// migrating, rebuilding, cloning, restoring, resizing, shutting_down.
	return cloud.InstancePending
}

func (l lInstance) instance() cloud.Instance {
	inst := cloud.Instance{ID: strconv.Itoa(l.ID), State: l.state(), OS: "linux"}
	for _, a := range l.IPv4 {
		if ip := net.ParseIP(a); ip != nil && !ip.IsPrivate() && !ip.IsLoopback() {
			inst.Address, inst.Public = a, true
			break
		}
	}
	if inst.Address == "" && l.IPv6 != "" {
		if a, _, _ := strings.Cut(l.IPv6, "/"); net.ParseIP(a) != nil {
			inst.Address, inst.Public = a, true
		}
	}
	return inst
}

// tokenTagOf returns the eridian-t- tag of l ("" when none).
func (l lInstance) tokenTagOf() string {
	for _, t := range l.Tags {
		if strings.HasPrefix(t, "eridian-t-") {
			return t
		}
	}
	return ""
}

func parseID(id string) (int, error) {
	n, err := strconv.Atoi(id)
	if err != nil || n <= 0 {
		return 0, invalid("instance", "%q is not a Linode ID", id)
	}
	return n, nil
}

// byToken lists the servers tagged for token (region "" = any), lowest ID
// first. The tag filter is sent as X-Filter and checked again here.
func byToken(ctx context.Context, c *restapi.Client, region, token string) ([]lInstance, error) {
	tag := TokenTag(token)
	all, err := list[lInstance](withFilter(ctx, map[string]any{"tags": tag}), c, "/linode/instances")
	if err != nil {
		return nil, classify(err)
	}
	var out []lInstance
	for _, l := range all {
		if slices.Contains(l.Tags, tag) && (region == "" || l.Region == region) && l.Status != "deleting" {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Find implements cloud.Provider.
func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	c, err := p.client(a)
	if err != nil {
		return nil, err
	}
	found, err := byToken(ctx, c, region, token)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	inst := found[0].instance()
	return &inst, nil
}

// Get implements cloud.Provider.
func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	n, err := parseID(id)
	if err != nil {
		return nil, err
	}
	c, err := p.client(a)
	if err != nil {
		return nil, err
	}
	l, err := getLinode(ctx, c, n)
	if err != nil || l == nil {
		return nil, err
	}
	inst := l.instance()
	return &inst, nil
}

func getLinode(ctx context.Context, c *restapi.Client, id int) (*lInstance, error) {
	var l lInstance
	if err := c.Do(ctx, http.MethodGet, "/linode/instances/"+itoa(id), nil, nil, &l); err != nil {
		if restapi.Status(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, classify(err)
	}
	return &l, nil
}

// createBody is POST /linode/instances.
type createBody struct {
	Label               string        `json:"label"`
	Region              string        `json:"region"`
	Type                string        `json:"type"`
	Image               string        `json:"image"`
	RootPass            string        `json:"root_pass"`
	Booted              bool          `json:"booted"`
	Tags                []string      `json:"tags"`
	Metadata            metadata      `json:"metadata"`
	InterfaceGeneration string        `json:"interface_generation"`
	FirewallID          *int          `json:"firewall_id,omitempty"`
	Interfaces          []linodeIface `json:"interfaces,omitempty"`
}

type metadata struct {
	UserData string `json:"user_data"`
}

// linodeIface is one Linode Interface (interface_generation linode): the
// public interface, secured by the server's firewall.
type linodeIface struct {
	FirewallID   int            `json:"firewall_id"`
	DefaultRoute map[string]any `json:"default_route"`
	Public       map[string]any `json:"public"`
}

// lockRoot adds a line locking root's password right after the shebang:
// the API wants a root credential, Eridian never uses it.
func lockRoot(script string) string {
	first, rest, _ := strings.Cut(script, "\n")
	return first + "\n# Akamai Linode: root's password was set by the API only because it requires one; it is not kept anywhere, so lock it.\n" +
		"passwd -l root >/dev/null 2>&1 || usermod -L root >/dev/null 2>&1 || true\n" + rest
}

const passAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!#%+-.=@^_~"

// rootPassword is a random 40-character password (root_pass: 11-128
// characters, no backslash or double quote) with every character class.
func rootPassword() (string, error) {
	for {
		b := make([]byte, 40)
		for i := range b {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passAlphabet))))
			if err != nil {
				return "", err
			}
			b[i] = passAlphabet[n.Int64()]
		}
		s := string(b)
		if strings.ContainsAny(s, "ABCDEFGHJKLMNPQRSTUVWXYZ") && strings.ContainsAny(s, "abcdefghijkmnopqrstuvwxyz") &&
			strings.ContainsAny(s, "23456789") && strings.ContainsAny(s, "!#%+-.=@^_~") {
			return s, nil
		}
	}
}

// tags are the server's tags: eridian, the token tag and the engine's
// tags as key=value (tags of 3-50 characters; longer ones are left out).
func tags(req cloud.CreateRequest) []string {
	out := []string{"eridian", TokenTag(req.Token)}
	for k, v := range req.Tags {
		if t := k + "=" + v; len(t) >= 3 && len(t) <= 50 {
			out = append(out, t)
		}
	}
	sort.Strings(out[2:])
	return out
}

// Create implements cloud.Provider.
//
// Idempotency. The Linode API has no client token and does not document
// labels as unique, so the adapter makes its own guarantee:
//
//  1. Create calls for one token are serialized in this controller
//     (concurrent calls wait, then find the first call's server);
//  2. before creating, the token's tag is looked up (Find): a retry, or a
//     call after a lost create answer, returns that server;
//  3. after a create answer that may hide a created server (network
//     error, 5xx), the tag is looked up again before failing;
//  4. after creating, the tag is looked up once more: if another
//     controller process created a server for the same token at the same
//     time, every server but the oldest (lowest ID) is deleted and the
//     oldest is returned, by both callers.
//
// What the provider guarantees: Linode IDs grow with creation, the tag is
// stored with the create request and the list is read after the write
// (not documented as strongly consistent; a delay could leave two servers
// for a moment, removed by the next Create or Find-and-Delete of the
// engine). Firewall labels are documented as unique, so the firewall is
// never duplicated.
func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	switch {
	case req.Token == "":
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInternal, "linode: idempotency token required"))
	case !regionRe.MatchString(req.Region):
		return cloud.Instance{}, invalid("region", "%q is not a Linode region ID", req.Region)
	case !typeRe.MatchString(req.Size):
		return cloud.Instance{}, invalid("size", "%q is not a Linode type", req.Size)
	case !imageRefRe.MatchString(req.Image):
		return cloud.Instance{}, invalid("image", "%q is not a Linode image ID", req.Image)
	case req.Network != "" && req.Network != NetworkPublic:
		return cloud.Instance{}, invalid("network", "Linode servers use the %q network (VPCs are not supported yet)", NetworkPublic)
	case len(req.Control.Sources) == 0:
		return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition,
			"linode: the controller's egress address is required to open SSH and the control listener to it"))
	}
	c, err := p.client(a)
	if err != nil {
		return cloud.Instance{}, err
	}
	unlock := p.lockToken(a, req.Token)
	defer unlock()
	if found, err := byToken(ctx, c, req.Region, req.Token); err != nil {
		return cloud.Instance{}, err
	} else if len(found) > 0 {
		// A retry: bring the firewall in step (the egress addresses may
		// have changed) and keep the server.
		if _, err := p.ensureFirewall(ctx, c, req.Token, wantRules(req.Bootstrap.Roles, req.Control, req.Web, false)); err != nil {
			return cloud.Instance{}, err
		}
		return p.settle(ctx, c, req, found)
	}
	if _, err := p.region(ctx, c, req.Region); err != nil {
		return cloud.Instance{}, err
	}
	im, err := getImage(ctx, c, req.Image)
	if err != nil {
		return cloud.Instance{}, err
	}
	if opt, ok := imageOption(im, req.Region); !ok {
		return cloud.Instance{}, invalid("image", "image %s is not available in %s", req.Image, req.Region)
	} else if opt.Disabled {
		return cloud.Instance{}, invalid("image", "image %s cannot be used: %s", req.Image, opt.Detail)
	}
	script, err := cloud.LinuxUserData(req.Bootstrap)
	if err != nil {
		return cloud.Instance{}, cloud.Permanent(err)
	}
	script = lockRoot(script)
	enc := base64.StdEncoding.EncodeToString([]byte(script))
	if len(enc) > MaxUserData {
		return cloud.Instance{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument,
			"linode: the first-boot data is %d bytes base64, above the Metadata service's %d", len(enc), MaxUserData))
	}
	fw, err := p.ensureFirewall(ctx, c, req.Token, wantRules(req.Bootstrap.Roles, req.Control, req.Web, false))
	if err != nil {
		return cloud.Instance{}, err
	}
	pass, err := rootPassword()
	if err != nil {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeInternal, "linode: no randomness for the root password")
	}
	// A client that also keeps the root password and the user data out of
	// error texts.
	cc, err := p.client(a, pass, enc)
	if err != nil {
		return cloud.Instance{}, err
	}
	body := createBody{Label: Label(req.Name, req.Token), Region: req.Region, Type: req.Size, Image: req.Image, RootPass: pass,
		Booted: true, Tags: tags(req), Metadata: metadata{UserData: enc}}
	p.mu.Lock()
	gen := cmpOr(p.generation[a.key], GenerationLegacy)
	p.mu.Unlock()
	var made lInstance
	err = p.post(ctx, cc, &body, gen, fw.ID, &made)
	if err != nil && restapi.Status(err) == http.StatusBadRequest && has(errText(err), interfaceErrors) {
		// The account allows only the other interface generation.
		other := GenerationLinode
		if gen == GenerationLinode {
			other = GenerationLegacy
		}
		if err = p.post(ctx, cc, &body, other, fw.ID, &made); err == nil {
			gen = other
			p.mu.Lock()
			p.generation[a.key] = other
			p.mu.Unlock()
		}
	}
	if err != nil {
		cerr := classify(err)
		if !cloud.IsPermanent(cerr) || has(errText(err), labelTaken) {
			// The server may exist although the answer was lost, or another
			// controller process created it with the same label meanwhile.
			if found, ferr := byToken(ctx, c, req.Region, req.Token); ferr == nil && len(found) > 0 {
				return p.settle(ctx, c, req, found)
			}
			return cloud.Instance{}, cerr
		}
		// Nothing was created: remove the firewall made for it.
		if found, ferr := byToken(ctx, c, "", req.Token); ferr == nil && len(found) == 0 {
			if derr := c.Do(ctx, http.MethodDelete, "/networking/firewalls/"+itoa(fw.ID), nil, nil, nil); derr != nil && restapi.Status(derr) != http.StatusNotFound {
				p.log.Warn("linode: firewall of a failed create not deleted", "firewall", fw.Label, "err", classify(derr))
			}
		}
		return cloud.Instance{}, cerr
	}
	p.log.Info("linode: created server", "linode", made.ID, "label", made.Label, "region", made.Region, "type", made.Type, "interfaces", gen)
	found, err := byToken(ctx, c, req.Region, req.Token)
	if err != nil {
		return cloud.Instance{}, err
	}
	if !slices.ContainsFunc(found, func(l lInstance) bool { return l.ID == made.ID }) {
		found = append(found, made)
		sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	}
	return p.settle(ctx, c, req, found)
}

func errText(err error) string {
	if e, ok := restapi.AsError(err); ok {
		return e.Message
	}
	return err.Error()
}

// post sends the create request in generation gen with firewall fwID.
func (p *Provider) post(ctx context.Context, c *restapi.Client, body *createBody, gen string, fwID int, out *lInstance) error {
	body.InterfaceGeneration, body.FirewallID, body.Interfaces = gen, nil, nil
	if gen == GenerationLinode {
		body.Interfaces = []linodeIface{{FirewallID: fwID, DefaultRoute: map[string]any{"ipv4": true, "ipv6": true}, Public: map[string]any{}}}
	} else {
		id := fwID
		body.FirewallID = &id
	}
	return c.Do(ctx, http.MethodPost, "/linode/instances", nil, body, out)
}

// settle keeps the oldest of the token's servers, deletes any other (a
// concurrent create elsewhere), makes sure the firewall is attached and
// tagged with the server, and returns it.
func (p *Provider) settle(ctx context.Context, c *restapi.Client, req cloud.CreateRequest, found []lInstance) (cloud.Instance, error) {
	keep := found[0]
	for _, extra := range found[1:] {
		p.log.Warn("linode: a second server was created for the same token; deleting it", "keep", keep.ID, "delete", extra.ID)
		if err := c.Do(ctx, http.MethodDelete, "/linode/instances/"+itoa(extra.ID), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			return cloud.Instance{}, classify(err)
		}
	}
	fw, err := findFirewall(ctx, c, FirewallLabel(req.Token), keep.ID)
	if err != nil {
		return cloud.Instance{}, err
	}
	if fw == nil {
		// The server exists without the firewall it was created with: it
		// must not stay reachable unfiltered.
		if err := c.Do(ctx, http.MethodDelete, "/linode/instances/"+itoa(keep.ID), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			return cloud.Instance{}, classify(err)
		}
		return cloud.Instance{}, apiv1.Errorf(apiv1.CodeUnavailable, "linode: server %d had no firewall and was deleted; retrying", keep.ID)
	}
	if err := p.linkFirewall(ctx, c, fw, keep.ID); err != nil {
		return cloud.Instance{}, err
	}
	if keep.InterfaceGeneration != GenerationLinode {
		if err := p.checkAttached(ctx, c, fw, keep.ID); err != nil {
			return cloud.Instance{}, err
		}
	}
	return keep.instance(), nil
}

// checkAttached verifies (legacy configuration interfaces) that the
// server's firewall lists it, attaching it otherwise; a server whose
// firewall cannot be attached is deleted.
func (p *Provider) checkAttached(ctx context.Context, c *restapi.Client, fw *firewall, id int) error {
	fws, err := list[firewall](ctx, c, "/linode/instances/"+itoa(id)+"/firewalls")
	if err != nil {
		return classify(err)
	}
	if slices.ContainsFunc(fws, func(f firewall) bool { return f.ID == fw.ID }) {
		return nil
	}
	aerr := c.Do(ctx, http.MethodPost, "/networking/firewalls/"+itoa(fw.ID)+"/devices", nil, map[string]any{"type": "linode", "id": id}, nil)
	if aerr == nil {
		return nil
	}
	p.log.Warn("linode: firewall could not be attached; deleting the server", "linode", id, "firewall", fw.Label, "err", classify(aerr))
	if err := c.Do(ctx, http.MethodDelete, "/linode/instances/"+itoa(id), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
		return classify(err)
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "linode: firewall %s could not be attached to server %d, which was deleted: %s", fw.Label, id, cloud.ErrorMessage(classify(aerr)))
}

// Delete implements cloud.Provider: the server, then its own firewall
// (found by its token label or the eridian-linode-<id> tag) unless another
// server still uses it, then the server's own tags no other object carries
// (card B8: Linode keeps a tag after its last object is deleted). Deleting
// a missing server succeeds and still removes a firewall left behind.
func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	n, err := parseID(id)
	if err != nil {
		return err
	}
	c, err := p.client(a)
	if err != nil {
		return err
	}
	l, err := getLinode(ctx, c, n)
	if err != nil {
		return err
	}
	label := ""
	var own []string
	if l != nil {
		if t := l.tokenTagOf(); t != "" {
			label = "eridian-" + strings.TrimPrefix(t, "eridian-t-")
		}
		own = append(own, l.Tags...)
		if err := c.Do(ctx, http.MethodDelete, "/linode/instances/"+itoa(n), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			return classify(err)
		}
		p.log.Info("linode: deleted server", "linode", n)
	}
	fw, err := findFirewall(ctx, c, label, n)
	if err != nil {
		return err
	}
	fwID := 0
	if fw != nil {
		devices, err := list[fwDevice](ctx, c, "/networking/firewalls/"+itoa(fw.ID)+"/devices")
		if err != nil {
			return classify(err)
		}
		shared := slices.ContainsFunc(devices, func(d fwDevice) bool { return d.Entity.Type == "linode" && d.Entity.ID != n })
		if !shared {
			if err := c.Do(ctx, http.MethodDelete, "/networking/firewalls/"+itoa(fw.ID), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
				return classify(err)
			}
			p.log.Info("linode: deleted firewall", "firewall", fw.Label)
			fwID = fw.ID
			own = append(own, fw.Tags...)
		}
	}
	p.cleanTags(ctx, c, own, n, fwID)
	return nil
}

// sharedTag reports whether t is a tag servers share (kept on delete):
// the eridian marker and the account tag.
func sharedTag(t string) bool { return t == "eridian" || strings.HasPrefix(t, "eridian-account=") }

// taggedObject is one entry of GET /tags/{label}.
type taggedObject struct {
	Type string `json:"type"`
	Data struct {
		ID int `json:"id"`
	} `json:"data"`
}

// cleanTags deletes the per-server tags (token, server, provision,
// firewall link) of a deleted server once nothing but the deleted server
// (linode, which may still be listed while it is being deleted) and its
// deleted firewall (fwID) carries them. Tags cost nothing: failures are
// logged, never returned.
func (p *Provider) cleanTags(ctx context.Context, c *restapi.Client, tags []string, linode, fwID int) {
	seen := map[string]bool{}
	for _, t := range tags {
		if seen[t] || sharedTag(t) || !strings.HasPrefix(t, "eridian") {
			continue
		}
		seen[t] = true
		objs, err := list[taggedObject](ctx, c, "/tags/"+url.PathEscape(t))
		if restapi.Status(err) == http.StatusNotFound {
			continue
		}
		if err != nil {
			p.log.Warn("linode: could not check the tag; kept", "tag", t, "error", cloud.ErrorMessage(classify(err)))
			continue
		}
		if slices.ContainsFunc(objs, func(o taggedObject) bool {
			return !(o.Type == "linode" && o.Data.ID == linode) && !(o.Type == "firewall" && o.Data.ID == fwID && fwID != 0)
		}) {
			continue // another object still carries it
		}
		if err := c.Do(ctx, http.MethodDelete, "/tags/"+url.PathEscape(t), nil, nil, nil); err != nil && restapi.Status(err) != http.StatusNotFound {
			p.log.Warn("linode: could not delete the server's tag", "tag", t, "error", cloud.ErrorMessage(classify(err)))
		}
	}
}

// fwDevice is one firewall device (a Linode, a Linode interface, a
// NodeBalancer).
type fwDevice struct {
	Entity struct {
		ID   int    `json:"id"`
		Type string `json:"type"`
	} `json:"entity"`
}
