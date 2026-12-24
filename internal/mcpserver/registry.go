// Package mcpserver is Eridian's Model Context Protocol server core
// (card MCP4), built on the official Go SDK
// (github.com/modelcontextprotocol/go-sdk).
//
// A Registry holds typed tools and resources registered by Modules: the
// core module here (eridian_identity, eridian_status, eridian_discover)
// and feature packages (fleet, delivery, the eridian_help guide) that wire
// themselves in with Register/AddResource. Registry.NewServer builds one
// *mcp.Server per client session bound to a Controller and the caller's
// identity; tools whose permissions the credential does not hold right now
// are not listed (and are refused if called anyway), so discovery follows
// the owner's role and the credential's grants as they change.
//
// Transports: RunStdio serves one session on stdin/stdout for `eridian mcp
// stdio`, calling the controller over HTTPS with an API credential read
// from the environment or a protected file. A remote transport (card MCP5)
// reuses the same Registry: it passes NewServer to
// mcp.NewStreamableHTTPHandler with its own Controller and Identity source.
//
// Secrets never appear in tool arguments (Register refuses input fields
// named like secrets), results (any output holding a credential is
// withheld) or logs (Secret redacts itself). The one exception is
// ToolSpec.SecretInputs: write-only secret material a tool stores for the
// user (stored-credential data), screened out of every result and error.
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
)

// Module registers a feature's tools and resources. Feature packages
// export one (for example fleet tools, card MCP6) and the transports pass
// them to NewRegistry.
type Module func(r *Registry)

// Tool groups used for discovery.
const (
	GroupCore     = "core"
	GroupGuide    = "guide"
	GroupFleet    = "fleet"
	GroupDelivery = "delivery"
)

// ToolSpec describes a tool. Permissions are controller permission names
// (auth.Perm*: "cluster.read", "service.edit", ...) that must all be in the
// credential's effective permissions for the tool to be listed or run;
// the controller enforces them again on every request.
type ToolSpec struct {
	Name        string // eridian_[a-z0-9_]+
	Title       string
	Description string
	Group       string
	Permissions []string
	// ReadOnly tools change nothing. Destructive tools may delete or
	// interrupt (ignored when ReadOnly). Idempotent tools can be retried.
	ReadOnly, Destructive, Idempotent bool
	// Anonymous tools are listed and run without a valid credential
	// (status, identity, discovery, help): they must not call
	// authenticated controller routes or must report the failure.
	Anonymous bool
	// Schema adjusts the input schema inferred from the In type (bounds,
	// enums, patterns, examples).
	Schema func(in *jsonschema.Schema)
	// SecretInputs names top-level input properties that carry secret
	// material the tool writes and never reads back (card "ST4 gap: MCP
	// create/rotate"). They are the only exception to the secret-name
	// guard. Their values are never logged; a result or error that would
	// contain one is withheld; input errors never echo them. The
	// controller decides whether the caller may pass secrets
	// (credentials.secret_write).
	SecretInputs []string
	// FieldHelp adds advice to the error of a call whose top-level input
	// property (key) does not match the schema.
	FieldHelp map[string]string
}

// Handler is a typed tool implementation. Errors should be *apiv1.Error
// (controller errors already are); others are reported as internal
// without their text.
type Handler[In, Out any] func(ctx context.Context, c *Call, in In) (Out, error)

// Call is what a handler gets besides its input.
type Call struct {
	// Controller performs controller API requests as the caller.
	Controller Controller
	// Identity is the caller's credential and owner; nil when no valid
	// credential is configured (only Anonymous tools run then).
	Identity *apiv1.CredentialIdentity
	// Audit identifies this call (request ID, tool, transport).
	Audit AuditContext
	// Mode is what a confirm-gated call asked for: ModePreview, ModeApply
	// (also when it passed a code without a mode) or "" (see confirm.go).
	Mode    string
	session *Session
}

// Has reports whether the caller holds perm now.
func (c *Call) Has(perm string) bool { return c.Identity != nil && hasAll(c.Identity, []string{perm}) }

// Session returns the MCP session the call belongs to.
func (c *Call) Session() *Session { return c.session }

type toolEntry struct {
	spec     ToolSpec
	tool     mcp.Tool
	resolved *jsonschema.Resolved
	confirm  confirmStyle
	run      func(ctx context.Context, c *Call, args json.RawMessage) (any, error)
}

// ResourceSpec describes a resource (fixed URI) or resource template.
// Exactly one of Resource and Template is set. Read gets the requested URI.
type ResourceSpec struct {
	Resource    *mcp.Resource
	Template    *mcp.ResourceTemplate
	Permissions []string
	Anonymous   bool
	Read        func(ctx context.Context, c *Call, uri string) (*mcp.ReadResourceResult, error)
}

func (s ResourceSpec) key() string {
	if s.Resource != nil {
		return s.Resource.URI
	}
	return s.Template.URITemplate
}

// Registry holds tool and resource definitions shared by every session
// and transport. Register everything before the first NewServer; a
// Registry is read-only afterwards and safe for concurrent sessions.
type Registry struct {
	tools        []*toolEntry
	byName       map[string]*toolEntry
	resources    []*ResourceSpec
	resourceKeys map[string]bool
	instructions []string
	frozen       bool
	freezeOnce   sync.Once
}

// freeze marks the registry read-only. Concurrent sessions (the remote
// transport) call it at once; only the first writes.
func (r *Registry) freeze() { r.freezeOnce.Do(func() { r.frozen = true }) }

// NewRegistry returns a registry holding the core tools and those of
// modules, in order.
func NewRegistry(modules ...Module) *Registry {
	r := &Registry{byName: map[string]*toolEntry{}, resourceKeys: map[string]bool{}}
	r.AddInstructions(coreInstructions)
	Core(r)
	for _, m := range modules {
		m(r)
	}
	return r
}

// AddInstructions appends a paragraph to the server instructions sent at
// initialization.
func (r *Registry) AddInstructions(text string) {
	r.mustOpen()
	if t := strings.TrimSpace(text); t != "" {
		r.instructions = append(r.instructions, t)
	}
}

func (r *Registry) mustOpen() {
	if r.frozen {
		panic("mcpserver: registry changed after a server was built")
	}
}

// ToolPrefix starts every tool name.
const ToolPrefix = "eridian_"

// Meta keys on every listed tool.
const (
	MetaGroup       = "eridian/group"
	MetaPermissions = "eridian/permissions"
)

var toolName = regexp.MustCompile(`^eridian_[a-z0-9_]{1,48}$`)

// ServerName is the MCP implementation name both transports report, and
// URIScheme the scheme of the resources they serve.
const (
	ServerName = "eridian"
	URIScheme  = "eridian://"
)

// secretNames are refused as input property names: secrets reach the
// server only from its environment, never from a model's arguments.
var secretNames = []string{"password", "passphrase", "secret", "token", "credential", "apikey", "api_key",
	"authorization", "bearer", "private_key", "privatekey", "cookie", "session_id", "otp", "totp"}

// Register adds a typed tool. It panics on programmer errors: a bad or
// duplicate name, a non-object input type, an input field named like a
// secret, or an unknown permission.
func Register[In, Out any](r *Registry, spec ToolSpec, h Handler[In, Out]) {
	r.mustOpen()
	if !toolName.MatchString(spec.Name) {
		panic(fmt.Sprintf("mcpserver: tool name %q must match %s", spec.Name, toolName))
	}
	if r.byName[spec.Name] != nil {
		panic(fmt.Sprintf("mcpserver: tool %q registered twice", spec.Name))
	}
	if spec.Description == "" || spec.Group == "" {
		panic(fmt.Sprintf("mcpserver: tool %q needs a description and a group", spec.Name))
	}
	for _, p := range spec.Permissions {
		if !slices.Contains(KnownPermissions, p) {
			panic(fmt.Sprintf("mcpserver: tool %q requires unknown permission %q", spec.Name, p))
		}
	}
	in, err := jsonschema.For[In](nil)
	if err != nil || in.Type != "object" {
		panic(fmt.Sprintf("mcpserver: tool %q input must be a struct: %v", spec.Name, err))
	}
	if name := secretPropertyExcept(in, spec.SecretInputs); name != "" {
		panic(fmt.Sprintf("mcpserver: tool %q input field %q looks like a secret; secrets come only from the server environment", spec.Name, name))
	}
	for _, name := range spec.SecretInputs {
		if in.Properties[name] == nil {
			panic(fmt.Sprintf("mcpserver: tool %q secret input %q is not an input property", spec.Name, name))
		}
	}
	if spec.Schema != nil {
		spec.Schema(in)
		// Schema may replace properties: the guard holds for the result.
		if name := secretPropertyExcept(in, spec.SecretInputs); name != "" {
			panic(fmt.Sprintf("mcpserver: tool %q input field %q looks like a secret; secrets come only from the server environment", spec.Name, name))
		}
	}
	style := confirmAliases(in)
	resolved, err := in.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("mcpserver: tool %q input schema: %v", spec.Name, err))
	}
	t := mcp.Tool{Name: spec.Name, Title: spec.Title, Description: spec.Description, InputSchema: in}
	if reflect.TypeFor[Out]().Kind() == reflect.Struct {
		if out, err := jsonschema.For[Out](&jsonschema.ForOptions{IgnoreInvalidTypes: true}); err == nil {
			t.OutputSchema = out
		}
	}
	ann := &mcp.ToolAnnotations{Title: spec.Title, ReadOnlyHint: spec.ReadOnly, IdempotentHint: spec.Idempotent || spec.ReadOnly,
		OpenWorldHint: new(bool)}
	if !spec.ReadOnly {
		d := spec.Destructive
		ann.DestructiveHint = &d
	}
	t.Annotations = ann
	t.Meta = mcp.Meta{MetaGroup: spec.Group, MetaPermissions: nonNil(spec.Permissions)}
	e := &toolEntry{spec: spec, tool: t, resolved: resolved, confirm: style,
		run: func(ctx context.Context, c *Call, args json.RawMessage) (any, error) {
			var v In
			if len(args) > 0 && string(args) != "null" {
				if err := json.Unmarshal(args, &v); err != nil {
					return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "arguments do not decode: %v", err)
				}
			}
			return h(ctx, c, v)
		}}
	r.tools = append(r.tools, e)
	r.byName[spec.Name] = e
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func secretName(name string) bool {
	n := strings.ToLower(name)
	for _, bad := range secretNames {
		if len(bad) <= 4 { // short words only as a whole name part ("otp", not "footprint")
			if n == bad || strings.HasPrefix(n, bad+"_") || strings.HasSuffix(n, "_"+bad) || strings.Contains(n, "_"+bad+"_") {
				return true
			}
			continue
		}
		if strings.Contains(n, bad) {
			return true
		}
	}
	return false
}

// secretProperty returns the first property (at any depth) named like a
// secret.
func secretProperty(s *jsonschema.Schema) string { return secretPropertyExcept(s, nil) }

// secretPropertyExcept is secretProperty skipping the top-level
// properties in allowed (ToolSpec.SecretInputs) and everything inside them.
func secretPropertyExcept(s *jsonschema.Schema, allowed []string) string {
	if s == nil {
		return ""
	}
	for name, p := range s.Properties {
		if slices.Contains(allowed, name) {
			continue
		}
		if secretName(name) {
			return name
		}
		if inner := secretProperty(p); inner != "" {
			return name + "." + inner
		}
	}
	if inner := secretProperty(s.Items); inner != "" {
		return "[]." + inner
	}
	return secretProperty(s.AdditionalProperties)
}

// AddResource adds a resource or resource template. It panics when both
// or neither of Resource and Template are set, or on a duplicate URI.
func (r *Registry) AddResource(spec ResourceSpec) {
	r.mustOpen()
	if (spec.Resource == nil) == (spec.Template == nil) || spec.Read == nil {
		panic("mcpserver: a resource needs exactly one of Resource and Template, and Read")
	}
	if r.resourceKeys[spec.key()] {
		panic(fmt.Sprintf("mcpserver: resource %q registered twice", spec.key()))
	}
	for _, p := range spec.Permissions {
		if !slices.Contains(KnownPermissions, p) {
			panic(fmt.Sprintf("mcpserver: resource %q requires unknown permission %q", spec.key(), p))
		}
	}
	r.resourceKeys[spec.key()] = true
	r.resources = append(r.resources, &spec)
}

// KnownPermissions are the controller permission names a tool may
// require: those an API credential can be granted (docs/api-credentials.md).
// team.manage and setup.manage are never grantable, so no tool needs them.
var KnownPermissions = []string{"audit.read", "team.read", "cluster.read", "cluster.edit",
	"customer.read", "customer.edit", "customer.manage", "service.read", "service.edit", "credentials.secret_write", "share_content.read", "service_log.read",
	"dns.read", "dns.edit"}

// ToolInfo describes a registered tool for discovery.
type ToolInfo struct {
	Name        string   `json:"name"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description"`
	Group       string   `json:"group"`
	Permissions []string `json:"permissions"`
	ReadOnly    bool     `json:"read_only"`
	Destructive bool     `json:"destructive"`
	Available   bool     `json:"available"`
	// Missing lists required permissions this credential lacks now.
	Missing []string `json:"missing,omitempty"`
	// Reason explains why an unavailable tool is hidden.
	Reason string `json:"reason,omitempty"`
}

// Tools lists every registered tool as seen by ident (nil: no valid
// credential), in registration order.
func (r *Registry) Tools(ident *apiv1.CredentialIdentity) []ToolInfo {
	out := make([]ToolInfo, 0, len(r.tools))
	for _, e := range r.tools {
		ti := ToolInfo{Name: e.spec.Name, Title: e.spec.Title, Description: firstSentence(e.spec.Description), Group: e.spec.Group,
			Permissions: nonNil(e.spec.Permissions), ReadOnly: e.spec.ReadOnly, Destructive: e.spec.Destructive && !e.spec.ReadOnly}
		ti.Available, ti.Missing = allowed(e.spec.Anonymous, e.spec.Permissions, ident)
		switch {
		case ti.Available:
		case ident == nil:
			ti.Reason = "needs a valid API credential"
		default:
			ti.Reason = "this credential lacks " + strings.Join(ti.Missing, ", ")
		}
		out = append(out, ti)
	}
	return out
}

// ToolDoc is a registered tool's full definition, for guides and
// generated documentation (the eridian_help tool pages, card MCP8).
type ToolDoc struct {
	Name        string   `json:"name"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description"`
	Group       string   `json:"group"`
	Permissions []string `json:"permissions"`
	ReadOnly    bool     `json:"read_only"`
	Destructive bool     `json:"destructive"`
	Idempotent  bool     `json:"idempotent"`
	Anonymous   bool     `json:"anonymous"`
	// InputSchema is the JSON Schema of the arguments (a copy).
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolDocs returns every tool registered so far, in registration order.
func (r *Registry) ToolDocs() []ToolDoc {
	out := make([]ToolDoc, 0, len(r.tools))
	for _, e := range r.tools {
		in, _ := json.Marshal(e.tool.InputSchema)
		out = append(out, ToolDoc{Name: e.spec.Name, Title: e.spec.Title, Description: e.spec.Description, Group: e.spec.Group,
			Permissions: slices.Clone(nonNil(e.spec.Permissions)), ReadOnly: e.spec.ReadOnly, Destructive: e.spec.Destructive && !e.spec.ReadOnly,
			Idempotent: e.spec.Idempotent || e.spec.ReadOnly, Anonymous: e.spec.Anonymous, InputSchema: in})
	}
	return out
}

// ValidateArguments checks args against a registered tool's input schema
// exactly as a call would (used to verify documented examples).
func (r *Registry) ValidateArguments(name string, args json.RawMessage) error {
	e, ok := r.byName[name]
	if !ok {
		return apiv1.Errorf(apiv1.CodeNotFound, "no tool %q", name)
	}
	var inst any
	if err := json.Unmarshal(args, &inst); err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "arguments are not JSON")
	}
	if err := e.resolved.Validate(inst); err != nil {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "arguments do not match the input schema: %v", err)
	}
	var v map[string]any
	if err := json.Unmarshal(args, &v); err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "arguments must be an object")
	}
	return nil
}

// ToolPermissions returns the permissions a registered tool needs and
// whether the tool exists (anonymous tools need none). The remote
// transport uses it to answer a call the token's scopes cannot cover with
// an OAuth insufficient_scope challenge.
func (r *Registry) ToolPermissions(name string) ([]string, bool) {
	e, ok := r.byName[name]
	switch {
	case !ok:
		return nil, false
	case e.spec.Anonymous:
		return nil, true
	}
	return slices.Clone(e.spec.Permissions), true
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return s
}

// allowed decides availability: anonymous entries always; others need an
// identity holding every permission.
func allowed(anonymous bool, perms []string, ident *apiv1.CredentialIdentity) (bool, []string) {
	if anonymous {
		return true, nil
	}
	if ident == nil {
		return false, slices.Clone(perms)
	}
	var missing []string
	for _, p := range perms {
		if !slices.Contains(ident.Credential.EffectivePermissions, p) {
			missing = append(missing, p)
		}
	}
	return len(missing) == 0, missing
}

func hasAll(ident *apiv1.CredentialIdentity, perms []string) bool {
	ok, _ := allowed(false, perms, ident)
	return ok
}
