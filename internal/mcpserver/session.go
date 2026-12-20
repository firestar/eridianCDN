package mcpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

// DefaultRefresh is how long a fetched identity is trusted before the next
// list or call re-reads it, so tools appear and disappear as the owner's
// role or the credential's grants change.
const DefaultRefresh = time.Minute

// SessionOptions bind a server to its caller.
type SessionOptions struct {
	// Controller performs the caller's API requests. Required.
	Controller Controller
	// Transport names the transport for audit context ("stdio",
	// "streamable-http").
	Transport string
	// Identity returns the caller's identity. Default: GET
	// /api/v1/credential through Controller.
	Identity func(ctx context.Context) (*apiv1.CredentialIdentity, error)
	// Credential, when set, is also searched for in outputs (in addition
	// to anything shaped like a credential) so it can never be returned.
	Credential Secret
	// Source describes where the credential came from (status output).
	Source *CredentialSource
	// SetupError explains why no credential is usable (missing variable,
	// insecure file); identity and status report it.
	SetupError error
	// Logger receives one line per tool call (never arguments or
	// secrets). Default: discard.
	Logger *slog.Logger
	// Refresh overrides DefaultRefresh.
	Refresh time.Duration
	// Now is a clock seam for tests.
	Now func() time.Time
}

// Session is one MCP client session: its server, caller and the identity
// that decides which tools it sees.
type Session struct {
	reg    *Registry
	opts   SessionOptions
	server *mcp.Server
	log    *slog.Logger

	mu        sync.Mutex
	ident     *apiv1.CredentialIdentity
	identErr  error
	fetched   time.Time
	tools     map[string]bool
	resources map[string]bool
}

// NewServer builds an MCP server for one session. The identity is fetched
// now (a failure leaves only anonymous tools listed and is reported by
// eridian_identity and eridian_status).
func (r *Registry) NewServer(ctx context.Context, opts SessionOptions) (*mcp.Server, *Session) {
	r.freeze()
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Refresh <= 0 {
		opts.Refresh = DefaultRefresh
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Transport == "" {
		opts.Transport = "stdio"
	}
	s := &Session{reg: r, opts: opts, log: opts.Logger, tools: map[string]bool{}, resources: map[string]bool{}}
	v := buildinfo.Get()
	s.server = mcp.NewServer(&mcp.Implementation{Name: ServerName, Title: "Eridian", Version: v.Version},
		&mcp.ServerOptions{
			Instructions: strings.Join(r.instructions, "\n\n"),
			Capabilities: &mcp.ServerCapabilities{
				Tools: &mcp.ToolCapabilities{ListChanged: true},
			},
		})
	s.server.AddReceivingMiddleware(s.refreshMiddleware)
	s.Refresh(ctx)
	return s.server, s
}

// Server returns the session's MCP server.
func (s *Session) Server() *mcp.Server { return s.server }

// Identity returns the cached identity and the error that prevented one.
func (s *Session) Identity() (*apiv1.CredentialIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ident, s.identErr
}

// Invalidate forces the next list or call to re-read the identity.
func (s *Session) Invalidate() {
	s.mu.Lock()
	s.fetched = time.Time{}
	s.mu.Unlock()
}

func (s *Session) stale() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts.Now().Sub(s.fetched) >= s.opts.Refresh
}

// Refresh re-reads the identity and installs or removes tools and
// resources to match it. The SDK notifies the client of list changes.
func (s *Session) Refresh(ctx context.Context) (*apiv1.CredentialIdentity, error) {
	var (
		ident *apiv1.CredentialIdentity
		err   = s.opts.SetupError
	)
	if err == nil {
		ident, err = s.fetchIdentity(ctx)
	}
	s.mu.Lock()
	// A transient failure keeps the last good identity: the controller
	// enforces permissions on every request anyway. Credential problems
	// drop it.
	if err == nil || IsCode(err, apiv1.CodeUnauthenticated) || s.opts.SetupError != nil {
		s.ident = ident
	}
	s.identErr = err
	s.fetched = s.opts.Now()
	cur := s.ident
	s.mu.Unlock()
	s.sync(cur)
	return cur, err
}

func (s *Session) fetchIdentity(ctx context.Context) (*apiv1.CredentialIdentity, error) {
	if s.opts.Identity != nil {
		return s.opts.Identity(ctx)
	}
	var id apiv1.CredentialIdentity
	if err := Get(ctx, s.opts.Controller, "/api/v1/credential", nil, &id); err != nil {
		return nil, err
	}
	if err := id.Validate(); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "controller sent an invalid credential identity")
	}
	return &id, nil
}

// sync makes the server's tool and resource lists match ident.
func (s *Session) sync(ident *apiv1.CredentialIdentity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var drop []string
	for _, e := range s.reg.tools {
		ok, _ := allowed(e.spec.Anonymous, e.spec.Permissions, ident)
		switch {
		case ok && !s.tools[e.spec.Name]:
			t := e.tool
			s.server.AddTool(&t, s.toolHandler(e))
			s.tools[e.spec.Name] = true
		case !ok && s.tools[e.spec.Name]:
			drop = append(drop, e.spec.Name)
			delete(s.tools, e.spec.Name)
		}
	}
	if len(drop) > 0 {
		s.server.RemoveTools(drop...)
	}
	var dropRes, dropTpl []string
	for _, rs := range s.reg.resources {
		ok, _ := allowed(rs.Anonymous, rs.Permissions, ident)
		k := rs.key()
		switch {
		case ok && !s.resources[k]:
			if rs.Resource != nil {
				res := *rs.Resource
				s.server.AddResource(&res, s.resourceHandler(rs))
			} else {
				tpl := *rs.Template
				s.server.AddResourceTemplate(&tpl, s.resourceHandler(rs))
			}
			s.resources[k] = true
		case !ok && s.resources[k]:
			if rs.Resource != nil {
				dropRes = append(dropRes, k)
			} else {
				dropTpl = append(dropTpl, k)
			}
			delete(s.resources, k)
		}
	}
	if len(dropRes) > 0 {
		s.server.RemoveResources(dropRes...)
	}
	if len(dropTpl) > 0 {
		s.server.RemoveResourceTemplates(dropTpl...)
	}
}

// refreshMiddleware re-reads a stale identity before listing or calling.
func (s *Session) refreshMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case "tools/list", "tools/call", "resources/list", "resources/read", "resources/templates/list":
			if s.stale() {
				s.Refresh(ctx)
			}
		}
		return next(ctx, method, req)
	}
}

func (s *Session) newCall(tool string) *Call {
	ident, _ := s.Identity()
	ac := AuditContext{RequestID: newRequestID(), Tool: tool, Transport: s.opts.Transport}
	if ident != nil {
		ac.CredentialID, ac.ActorUserID = ident.Credential.ID, ident.User.ID
	}
	return &Call{Controller: s.opts.Controller, Identity: ident, Audit: ac, session: s}
}

// toolHandler wraps a typed tool: input validation, permission re-check,
// audit context, structured errors, secret screening and one log line.
func (s *Session) toolHandler(e *toolEntry) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := s.opts.Now()
		call := s.newCall(e.spec.Name)
		res, code := s.runTool(WithAudit(ctx, call.Audit), e, call, req.Params.Arguments)
		s.log.Info("mcp tool call", "tool", e.spec.Name, "request_id", call.Audit.RequestID,
			"transport", call.Audit.Transport, "credential_id", call.Audit.CredentialID,
			"outcome", code, "duration_ms", s.opts.Now().Sub(start).Milliseconds())
		return res, nil
	}
}

func (s *Session) runTool(ctx context.Context, e *toolEntry, call *Call, args json.RawMessage) (*mcp.CallToolResult, string) {
	var secrets [][]byte // ToolSpec.SecretInputs values, screened out of results and errors
	fail := func(err error) (*mcp.CallToolResult, string) {
		if IsCode(err, apiv1.CodeUnauthenticated) || IsCode(err, apiv1.CodePermissionDenied) {
			s.Invalidate() // the owner or credential changed: re-read before the next list
		}
		if len(secrets) > 0 {
			if b, _ := json.Marshal(toErrorInfo(err)); holdsAny(b, secrets) {
				err = errSecretInputInOutput
			}
		}
		return errorResult(err, call.Audit), string(apiv1.CodeOf(err))
	}
	if ok, missing := allowed(e.spec.Anonymous, e.spec.Permissions, call.Identity); !ok {
		if call.Identity == nil {
			_, err := s.Identity()
			if err == nil {
				err = errNoCredential
			}
			return fail(err)
		}
		return fail(apiv1.Errorf(apiv1.CodePermissionDenied, "%s needs %s, which this API credential does not hold",
			e.spec.Name, strings.Join(missing, ", ")).WithDetail("permission", missing[0]))
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var inst any
	if err := json.Unmarshal(args, &inst); err != nil {
		return fail(apiv1.NewError(apiv1.CodeInvalidArgument, "arguments are not JSON"))
	}
	secrets = secretValues(inst, e.spec.SecretInputs)
	if err := e.resolved.Validate(inst); err != nil {
		if len(e.spec.SecretInputs) > 0 { // validator messages may quote values
			return fail(apiv1.NewError(apiv1.CodeInvalidArgument, "arguments do not match the input schema (details withheld: "+
				"the input holds secret material); check the tool's input schema"))
		}
		return fail(apiv1.Errorf(apiv1.CodeInvalidArgument, "arguments do not match the input schema: %v", err))
	}
	out, err := e.run(ctx, call, args)
	if err != nil {
		return fail(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return fail(apiv1.Wrap(apiv1.CodeInternal, err, "encode result"))
	}
	if containsSecret(b, s.opts.Credential) {
		return fail(errSecretInOutput)
	}
	if holdsAny(b, secrets) {
		return fail(errSecretInputInOutput)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
		StructuredContent: json.RawMessage(b),
		Meta:              mcp.Meta{MetaAudit: call.Audit},
	}, "ok"
}

func (s *Session) resourceHandler(rs *ResourceSpec) mcp.ResourceHandler {
	return func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		call := s.newCall("resource")
		ok, missing := allowed(rs.Anonymous, rs.Permissions, call.Identity)
		if !ok {
			if call.Identity == nil {
				return nil, errNoCredential
			}
			return nil, apiv1.Errorf(apiv1.CodePermissionDenied, "this resource needs %s", strings.Join(missing, ", "))
		}
		res, err := rs.Read(WithAudit(ctx, call.Audit), call, req.Params.URI)
		if err != nil {
			return nil, err
		}
		if b, mErr := json.Marshal(res); mErr != nil || containsSecret(b, s.opts.Credential) {
			return nil, errSecretInOutput
		}
		return res, nil
	}
}
