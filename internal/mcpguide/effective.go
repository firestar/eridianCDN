package mcpguide

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// Value sources in an effective report.
const (
	SourceFile     = "file"     // set in the configuration file
	SourceFlag     = "flag"     // replaced by a command-line flag (--role)
	SourceDefault  = "default"  // unset or zero: the built-in default applies
	SourceDerived  = "derived"  // unset: computed from other settings
	SourceUnset    = "unset"    // unset, no built-in value (feature off or required)
	SourceDisabled = "disabled" // its optional section is absent, so the feature is off
	SourceInactive = "inactive" // set or not, no enabled role reads it
)

// Withheld replaces values of secret-reference keys.
const Withheld = "(set; value withheld)"

// EffectiveValue is one file key in an effective report. Configured is
// the value as written (JSON), Default the built-in value, Effective the
// value the process would run with.
type EffectiveValue struct {
	Key          string   `json:"key"`
	Set          bool     `json:"set"`
	Configured   string   `json:"configured,omitempty"`
	Default      string   `json:"default,omitempty"`
	Effective    string   `json:"effective,omitempty"`
	Source       string   `json:"source"`
	Note         string   `json:"note,omitempty"`
	OverriddenBy []string `json:"overridden_by,omitempty"`
}

// EffectiveReport explains a configuration document key by key. Problems
// are the `eridian config validate` findings; a process refuses to start
// while there are any.
type EffectiveReport struct {
	Roles    []apiv1.Role     `json:"roles"`
	Valid    bool             `json:"valid"`
	Problems []config.Problem `json:"problems,omitempty"`
	Values   []EffectiveValue `json:"values"`
	Notes    []string         `json:"notes"`
}

// optional sections whose absence turns a feature off (their keys'
// defaults do not apply).
var featureSections = []string{"controller.remote_enroll", "controller.cloud", "controller.acme", "controller.smtp", "accept_enrollment"}

// Effective reports the configuration document raw (eridian.json bytes)
// against the catalog. roleOverride replaces the file's roles as
// `--role` does. It decodes strictly (unknown fields are an error, as at
// startup), never reads files the configuration references and never
// returns values of secret-reference keys. Cluster-wide and per-server
// settings live on the controller and are listed in Notes only.
func (g *Guide) Effective(raw []byte, roleOverride []apiv1.Role) (*EffectiveReport, error) {
	cfg, err := config.Parse(raw)
	if err != nil {
		return nil, err
	}
	if len(roleOverride) > 0 {
		cfg.Roles = slices.Clone(roleOverride)
	}
	rep := &EffectiveReport{Roles: slices.Clone(cfg.Roles), Valid: true, Values: []EffectiveValue{}}
	if verr := cfg.Validate(); verr != nil {
		var ve *config.ValidationError
		if errors.As(verr, &ve) {
			rep.Problems = g.redactProblems(ve.Problems)
		}
		rep.Valid = false
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	for _, k := range g.keys {
		if k.Scope != ScopeFile || strings.Contains(k.Key, "[]") {
			continue
		}
		rep.Values = append(rep.Values, g.effectiveValue(k, doc, cfg, len(roleOverride) > 0))
	}
	rep.Notes = []string{
		"Cluster-wide peer transport settings (transport.*) and per-group/per-server agent settings (agent_settings.*) are stored by the controller and replace some of these values on approved nodes at runtime; see the overridden_by keys.",
		"Runtime settings (settings.*) are managed in the console, API and MCP: file keys they name in overridden_by are imported once and are seeds only afterwards.",
		"Configuration file changes take effect after a service restart, except certificate files (reloaded automatically) and credential files (read on each use).",
		"Secret references (key, password and credential files) are reported only as set or unset; their paths and content are withheld.",
	}
	return rep, nil
}

// redactProblems withholds the quoted values validation echoes back
// ("must be an absolute path, got %q") for secret-reference keys.
func (g *Guide) redactProblems(ps []config.Problem) []config.Problem {
	out := make([]config.Problem, len(ps))
	for i, p := range ps {
		if k, ok := g.ConfigKey(p.Field); ok && k.SecretRef {
			p.Message = quoted.ReplaceAllString(p.Message, `"`+Withheld+`"`)
		}
		out[i] = p
	}
	return out
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

func (g *Guide) effectiveValue(k ConfigKey, doc map[string]any, cfg *config.Config, rolesFromFlag bool) EffectiveValue {
	ev := EffectiveValue{Key: k.Key, Default: k.Default, OverriddenBy: append([]string(nil), k.OverriddenBy...)}
	v, present := lookupPath(doc, k.Key)
	ev.Set = present
	if present {
		ev.Configured = describe(k, v)
	}
	active := len(k.Roles) == 0
	for _, r := range k.Roles {
		active = active || cfg.Has(r)
	}
	switch {
	case k.Key == "roles" && rolesFromFlag:
		ev.Source, ev.Effective, ev.Note = SourceFlag, describeRoles(cfg.Roles), "--role replaces the file's roles"
		return ev
	case !active:
		ev.Source = SourceInactive
		ev.Note = "no enabled role reads this key (" + rolesText(k.Roles) + ")"
		return ev
	}
	for _, sec := range featureSections {
		if strings.HasPrefix(k.Key, sec+".") {
			if _, ok := lookupPath(doc, sec); !ok {
				ev.Source, ev.Note = SourceDisabled, sec+" is not configured"
				return ev
			}
		}
	}
	zero := present && isZero(v)
	switch {
	case present && !zero:
		ev.Source, ev.Effective = SourceFile, ev.Configured
	case k.Default != "":
		ev.Source, ev.Effective = SourceDefault, k.Default
		if zero {
			ev.Note = "zero or empty value means the built-in default"
		}
	default:
		if d, note, ok := derive(k.Key, cfg); ok {
			ev.Source, ev.Effective, ev.Note = SourceDerived, d, note
		} else {
			ev.Source = SourceUnset
			if k.DefaultNote != "" {
				ev.Note = k.DefaultNote
			}
		}
	}
	for _, o := range k.OverriddenBy {
		// Runtime settings (card ST1): the file value is a seed only, shadowed
		// by the cluster setting once imported.
		if strings.HasPrefix(o, "settings.") && present {
			ev.Note = "seed only: imported once into the cluster setting " + o +
				" on the first controller start after upgrade; the console/API value wins afterwards (shadowed)"
		}
	}
	if len(k.OverriddenBy) > 0 && ev.Note == "" {
		ev.Note = "may be replaced at runtime by " + strings.Join(k.OverriddenBy, ", ")
	}
	return ev
}

// derive computes defaults that depend on other settings.
func derive(key string, cfg *config.Config) (value, note string, ok bool) {
	switch key {
	case "controller.smtp.port":
		if c := cfg.Controller; c != nil && c.SMTP != nil {
			return strconv.Itoa(c.SMTP.EffectivePort()), "default port for security " + c.SMTP.Mode(), true
		}
	case "edge.public_https_port":
		if e := cfg.Edge; e != nil && e.TLSListen != "" {
			if _, p, err := net.SplitHostPort(e.TLSListen); err == nil {
				return p, "the port of edge.tls_listen", true
			}
		}
	case "controller_url":
		if cfg.Has(apiv1.RoleController) && cfg.Controller != nil && cfg.Controller.NodeListen != "" {
			return "", "controller runs in this process: node roles use controller.node_listen on loopback", true
		}
	case "agent.advertise":
		if a := cfg.Agent; a != nil && a.Listen != "" {
			if h, p, err := net.SplitHostPort(a.Listen); err == nil {
				if ip := net.ParseIP(h); h != "" && (ip == nil || !ip.IsUnspecified()) {
					return a.Listen, "agent.listen has a specific host", true
				}
				return ":" + p, "completed by the controller with the address this node connects from", true
			}
		}
	}
	return "", "", false
}

func lookupPath(doc map[string]any, key string) (any, bool) {
	var cur any = doc
	for _, p := range strings.Split(key, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[p]; !ok {
			return nil, false
		}
	}
	return cur, cur != nil
}

func describe(k ConfigKey, v any) string {
	if k.SecretRef {
		return Withheld
	}
	switch x := v.(type) {
	case []any:
		if k.Type == "list" && len(x) > 0 {
			if _, obj := x[0].(map[string]any); obj {
				return fmt.Sprintf("%d item(s)", len(x))
			}
		}
	case map[string]any:
		return "(section set)"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func isZero(v any) bool {
	switch x := v.(type) {
	case json.Number:
		return x.String() == "0"
	case string:
		if x == "" {
			return true
		}
		d, err := time.ParseDuration(x)
		return err == nil && d == 0
	case bool:
		return false
	}
	return false
}

func describeRoles(rs []apiv1.Role) string {
	b, _ := json.Marshal(rs)
	return string(b)
}

func rolesText(rs []apiv1.Role) string {
	var s []string
	for _, r := range rs {
		s = append(s, string(r))
	}
	return strings.Join(s, ", ")
}
