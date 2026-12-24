package mcpdns

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Confirmation protocol, the same as the delivery tools'
// (internal/mcpdelivery/confirm.go): a change that deletes, replaces or
// takes a nameserver out of service is first returned as an impact
// preview with a code, an HMAC over tool, credential, expiry and binding
// (exactly what will be sent and the revisions it rests on). Calling the
// tool again with the same arguments and confirm=<code> rebuilds the plan
// from fresh state and applies it only when the code verifies against
// that binding; a code applies once and expires.

// Confirmation is what to pass back to apply a previewed change.
type Confirmation struct {
	Code         string    `json:"code" jsonschema:"pass back unchanged as confirm, with the same arguments, after the user approved the impact"`
	ExpiresAt    time.Time `json:"expires_at"`
	Instructions string    `json:"instructions"`
}

// Impact describes what a change does, for the user to approve.
type Impact struct {
	Action     string   `json:"action"`
	Disruptive bool     `json:"disruptive" jsonschema:"deletes or replaces records, or changes what nameservers answer"`
	Summary    []string `json:"summary"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Change is the result of a confirm-gated tool: the preview (always), and
// either a confirmation to apply it (applied false) or the result.
type Change[P, R any] struct {
	Applied      bool          `json:"applied"`
	Impact       Impact        `json:"impact"`
	Preview      P             `json:"preview"`
	Confirmation *Confirmation `json:"confirmation,omitempty"`
	Result       *R            `json:"result,omitempty"`
	// Next says what to do after this call.
	Next string `json:"next,omitempty"`
}

type plan[P, R any] struct {
	impact  Impact
	preview P
	bind    any
	direct  bool // applies without confirmation
	// blocked: nothing can be applied (preview problems, or nothing to
	// do); blockedReason is the error's details.reason.
	blocked, blockedReason string
	apply                  func(ctx context.Context) (R, error)
}

const confirmPrefix = "mcf1."

type confirmer struct {
	key []byte
	ttl time.Duration
	now func() time.Time

	mu   sync.Mutex
	used map[string]time.Time
}

func (k *confirmer) reserve(code string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	for c, exp := range k.used {
		if exp.Before(now) {
			delete(k.used, c)
		}
	}
	if _, dup := k.used[code]; dup {
		return confirmError("confirmation_used", "this confirmation was already used; the change was applied (or is being applied). Read the domain "+
			"to see its state; preview again for a new change")
	}
	if k.used == nil {
		k.used = map[string]time.Time{}
	}
	k.used[code] = now.Add(k.ttl + time.Minute)
	return nil
}

func (k *confirmer) release(code string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.used, code)
}

func credentialID(c *mcpserver.Call) string {
	if c.Identity == nil {
		return ""
	}
	return c.Identity.Credential.ID
}

func (k *confirmer) mac(tool, cred string, exp uint64, bind []byte) []byte {
	h := hmac.New(sha256.New, k.key)
	var e [8]byte
	binary.BigEndian.PutUint64(e[:], exp)
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write([]byte(cred))
	h.Write([]byte{0})
	h.Write(e[:])
	h.Write(bind)
	return h.Sum(nil)[:18]
}

func (k *confirmer) issue(c *mcpserver.Call, tool string, bind any) (Confirmation, error) {
	b, err := json.Marshal(bind)
	if err != nil {
		return Confirmation{}, apiv1.Wrap(apiv1.CodeInternal, err, "encode confirmation")
	}
	exp := k.now().Add(k.ttl).Truncate(time.Second)
	buf := make([]byte, 8, 26)
	binary.BigEndian.PutUint64(buf, uint64(exp.Unix()))
	buf = append(buf, k.mac(tool, credentialID(c), uint64(exp.Unix()), b)...)
	return Confirmation{Code: confirmPrefix + base64.RawURLEncoding.EncodeToString(buf), ExpiresAt: exp.UTC(),
		Instructions: "Nothing was changed. Show the impact to the user; if they approve, call " + tool +
			" again with the same arguments and confirm set to this code."}, nil
}

func confirmError(reason, msg string) error {
	return apiv1.NewError(apiv1.CodeFailedPrecondition, msg).WithField("confirm").WithDetail("reason", reason)
}

func (k *confirmer) check(c *mcpserver.Call, tool string, bind any, code string) error {
	raw, ok := strings.CutPrefix(code, confirmPrefix)
	buf, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if !ok || err != nil || len(buf) != 26 {
		return confirmError("confirmation_invalid", "confirm is not a code this server issued; call "+tool+" without confirm to preview the change")
	}
	exp := binary.BigEndian.Uint64(buf[:8])
	if int64(exp) < k.now().Unix() {
		return confirmError("confirmation_expired", "the confirmation expired; call "+tool+" without confirm to preview the change again")
	}
	b, err := json.Marshal(bind)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "encode confirmation")
	}
	if !hmac.Equal(buf[8:], k.mac(tool, credentialID(c), exp, b)) {
		return confirmError("impact_changed", "the confirmation does not match this change: the arguments differ from the preview or the "+
			"domain changed since; call "+tool+" without confirm, show the new impact to the user and confirm again")
	}
	return nil
}

// run previews or applies p.
func run[P, R any](ctx context.Context, m *module, c *mcpserver.Call, confirm string, p plan[P, R]) (Change[P, R], error) {
	tool := c.Audit.Tool
	out := Change[P, R]{Impact: p.impact, Preview: p.preview}
	if out.Impact.Summary == nil {
		out.Impact.Summary = []string{}
	}
	if p.blocked != "" {
		if confirm != "" || c.Mode == mcpserver.ModeApply {
			return Change[P, R]{}, apiv1.NewError(apiv1.CodeFailedPrecondition, p.blocked).WithDetail("reason", p.blockedReason)
		}
		out.Next = p.blocked
		return out, nil
	}
	if p.direct && c.Mode == mcpserver.ModePreview {
		return out, nil
	}
	if !p.direct {
		if confirm == "" && c.Mode == mcpserver.ModeApply {
			return Change[P, R]{}, confirmError("confirmation_required", "this change needs the user's approval: call "+tool+
				" with mode preview (or without confirm), show the impact to the user and pass back the code it returns")
		}
		if confirm == "" {
			cf, err := m.cf.issue(c, tool, p.bind)
			if err != nil {
				return Change[P, R]{}, err
			}
			out.Confirmation = &cf
			return out, nil
		}
		if err := m.cf.check(c, tool, p.bind, confirm); err != nil {
			return Change[P, R]{}, err
		}
		if err := m.cf.reserve(confirm); err != nil {
			return Change[P, R]{}, err
		}
	}
	r, err := p.apply(ctx)
	if err != nil {
		if !p.direct {
			m.cf.release(confirm)
		}
		return Change[P, R]{}, err
	}
	out.Applied, out.Result = true, &r
	return out, nil
}
