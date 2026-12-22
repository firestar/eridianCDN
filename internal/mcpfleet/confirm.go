package mcpfleet

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Write tools run in two steps. mode "preview" (the default) reads the
// current state, reports the impact and returns a single-use confirmation
// bound to this server, the caller's credential, the tool, the exact
// request and the revisions (or state) it was computed from. mode "apply"
// with that confirmation performs the change against those revisions, so
// the controller refuses it (revision_mismatch) when anything changed in
// between. Disruptive changes cannot be applied without one; others may be
// applied directly with explicit revisions.

// Confirmation limits.
const (
	ConfirmTTL     = 10 * time.Minute
	maxGrants      = 2048
	confirmPrefix  = "mcf1_"
	confirmRandLen = 16
)

// Modes of write tools.
const (
	ModePreview = mcpserver.ModePreview
	ModeApply   = mcpserver.ModeApply
)

type grant struct {
	tool, cred, digest string
	revs               map[string]uint64
	state              string
	exp                time.Time
}

// confirmer issues and redeems confirmations. Grants live in memory only:
// a restart invalidates them (preview again).
type confirmer struct {
	now func() time.Time
	ttl time.Duration

	mu     sync.Mutex
	grants map[string]*grant
}

func newConfirmer(now func() time.Time) *confirmer {
	if now == nil {
		now = time.Now
	}
	return &confirmer{now: now, ttl: ConfirmTTL, grants: map[string]*grant{}}
}

// digest canonicalizes a request (encoding/json sorts map keys; structs
// keep field order).
func digest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func credID(c *mcpserver.Call) string {
	if c == nil || c.Identity == nil {
		return ""
	}
	return c.Identity.Credential.ID
}

// issue stores a grant and returns its confirmation and expiry.
func (c *confirmer) issue(call *mcpserver.Call, tool string, req any, revs map[string]uint64, state string) (string, time.Time) {
	var b [confirmRandLen]byte
	_, _ = rand.Read(b[:])
	tok := confirmPrefix + hex.EncodeToString(b[:])
	now := c.now()
	exp := now.Add(c.ttl).UTC().Truncate(time.Second)
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, g := range c.grants {
		if !now.Before(g.exp) {
			delete(c.grants, k)
		}
	}
	if len(c.grants) >= maxGrants { // drop the oldest
		var oldest string
		for k, g := range c.grants {
			if oldest == "" || g.exp.Before(c.grants[oldest].exp) {
				oldest = k
			}
		}
		delete(c.grants, oldest)
	}
	c.grants[tok] = &grant{tool: tool, cred: credID(call), digest: digest(req), revs: revs, state: state, exp: exp}
	return tok, exp
}

var errBadConfirmation = apiv1.NewError(apiv1.CodeInvalidArgument,
	"confirmation is not one this server issued for exactly this request and credential (or it was already used); "+
		"call the tool again with mode preview and pass the confirmation it returns").WithField("confirmation")

// redeem checks and consumes a confirmation. A mismatching one is not
// consumed, so a typo does not burn the user's reviewed preview.
func (c *confirmer) redeem(call *mcpserver.Call, tool, tok string, req any) (*grant, error) {
	tok = strings.TrimSpace(tok)
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.grants[tok]
	if g == nil || g.tool != tool || g.cred != credID(call) || g.digest != digest(req) {
		return nil, errBadConfirmation
	}
	delete(c.grants, tok)
	if !c.now().Before(g.exp) {
		return nil, apiv1.NewError(apiv1.CodeFailedPrecondition,
			"the confirmation expired; preview the change again and confirm it with the user").WithField("confirmation")
	}
	return g, nil
}

// ChangeResult is the result of every write tool. In preview nothing
// changed: Impact describes what apply would do, Confirmation (with
// ConfirmationExpiresAt) authorizes exactly that. After apply, Result
// holds the controller's answer.
type ChangeResult[I, R any] struct {
	Mode    string `json:"mode" jsonschema:"preview or apply"`
	Applied bool   `json:"applied" jsonschema:"whether the controller was changed by this call"`
	// Disruptive changes interrupt delivery, replication or trust; they
	// need RequiresConfirmation and the user's explicit approval.
	Disruptive           bool       `json:"disruptive"`
	DisruptiveReasons    []string   `json:"disruptive_reasons,omitempty"`
	RequiresConfirmation bool       `json:"requires_confirmation"`
	Impact               I          `json:"impact"`
	Warnings             []string   `json:"warnings,omitempty"`
	Confirmation         string     `json:"confirmation,omitempty" jsonschema:"pass back with mode apply to perform exactly this change; single use"`
	ConfirmationExpires  *time.Time `json:"confirmation_expires_at,omitempty"`
	Result               *R         `json:"result,omitempty"`
	Next                 string     `json:"next,omitempty" jsonschema:"what to do next"`
}

// checkMode validates the mode argument.
func checkMode(m string) (string, error) {
	switch m {
	case "", ModePreview:
		return ModePreview, nil
	case ModeApply:
		return ModeApply, nil
	}
	return "", apiv1.Errorf(apiv1.CodeInvalidArgument, "mode must be preview or apply").WithField("mode")
}

func previewNext(disruptive bool) string {
	if disruptive {
		return "Nothing changed. This change is disruptive: show the impact to the user, and only after they explicitly approve it " +
			"call the tool again with the same arguments, mode apply and this confirmation."
	}
	return "Nothing changed. To perform it, call the tool again with the same arguments, mode apply and this confirmation."
}

const confirmRequired = "this change is disruptive and needs the confirmation from a preview of exactly this request; " +
	"call with mode preview, show the impact to the user and apply only with their approval"

func errNeedConfirmation(reasons []string) error {
	e := apiv1.NewError(apiv1.CodeFailedPrecondition, confirmRequired).WithField("confirmation")
	if len(reasons) > 0 {
		e = e.WithDetail("disruptive", strings.Join(reasons, "; "))
	}
	return e
}
