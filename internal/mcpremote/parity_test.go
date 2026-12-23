package mcpremote_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// surface is what a client discovers: tool definitions (name, schemas,
// annotations), resource URIs and templates.
type surface struct {
	tools     map[string]string
	resources []string
	templates []string
}

func discover(t *testing.T, cs *mcp.ClientSession) surface {
	t.Helper()
	ctx := context.Background()
	s := surface{tools: map[string]string{}}
	for tl, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(tl)
		s.tools[tl.Name] = string(b)
	}
	for r, err := range cs.Resources(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		s.resources = append(s.resources, r.URI)
	}
	for tp, err := range cs.ResourceTemplates(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		s.templates = append(s.templates, tp.URITemplate)
	}
	slices.Sort(s.resources)
	slices.Sort(s.templates)
	return s
}

// stdioSession serves mcpmodules.All() the way `eridian mcp stdio` does
// (same registry constructor, transport "stdio") with an identity holding
// perms.
func stdioSession(t *testing.T, perms []string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	id := &apiv1.CredentialIdentity{Credential: apiv1.APICredential{ID: "apic_parity", EffectivePermissions: perms, Permissions: perms},
		User: apiv1.User{ID: "usr_parity", Role: apiv1.UserOwner, Status: apiv1.UserActive}}
	srv, _ := reg.NewServer(ctx, mcpserver.SessionOptions{Controller: unreachable{}, Transport: "stdio",
		Identity: func(context.Context) (*apiv1.CredentialIdentity, error) { return id, nil }})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "stdio-parity", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

type unreachable struct{}

func (unreachable) Call(context.Context, mcpserver.Request, any) error {
	return apiv1.NewError(apiv1.CodeUnavailable, "not reachable in this test")
}
func (unreachable) Endpoint() mcpserver.Endpoint {
	return mcpserver.Endpoint{URL: "https://eridian.example.net"}
}

func effective(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	_, text := callTool(t, cs, "eridian_identity", map[string]any{})
	var out mcpserver.IdentityOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("identity: %v %s", err, text)
	}
	return out.Credential.EffectivePermissions
}

func diffSurface(t *testing.T, what string, remote, local surface) {
	t.Helper()
	for name, def := range remote.tools {
		if l, ok := local.tools[name]; !ok {
			t.Errorf("%s: %s served remotely only", what, name)
		} else if l != def {
			t.Errorf("%s: %s differs:\nremote %s\nstdio  %s", what, name, def, l)
		}
	}
	for name := range local.tools {
		if _, ok := remote.tools[name]; !ok {
			t.Errorf("%s: %s served on stdio only", what, name)
		}
	}
	if !slices.Equal(remote.resources, local.resources) {
		t.Errorf("%s: resources differ: remote %d, stdio %d", what, len(remote.resources), len(local.resources))
	}
	if !slices.Equal(remote.templates, local.templates) {
		t.Errorf("%s: templates differ: %v vs %v", what, remote.templates, local.templates)
	}
}

// TestTransportParity: the controller's /mcp with an OAuth grant and a
// stdio session holding the same permissions expose identical tools,
// resources and templates from mcpmodules.All(), and the guide answers on
// both.
func TestTransportParity(t *testing.T) {
	f := newFixtureModules(t, nil, mcpmodules.All()...)
	owner := f.owner()

	full := f.connect(owner, mcpserver.KnownPermissions...)
	perms := effective(t, full.cs)
	slices.Sort(perms)
	if !slices.Equal(perms, slices.Sorted(slices.Values(mcpserver.KnownPermissions))) {
		t.Fatalf("owner grant effective permissions %v", perms)
	}
	remote, local := discover(t, full.cs), discover(t, stdioSession(t, perms))
	if len(remote.tools) != 122 || len(remote.resources) < 200 || len(remote.templates) != 2 {
		t.Fatalf("remote surface: %d tools, %d resources, %d templates", len(remote.tools), len(remote.resources), len(remote.templates))
	}
	diffSurface(t, "all scopes", remote, local)

	reader := f.connect(owner, "cluster.read")
	rp := effective(t, reader.cs)
	rRemote, rLocal := discover(t, reader.cs), discover(t, stdioSession(t, rp))
	diffSurface(t, "cluster.read", rRemote, rLocal)
	if _, ok := rRemote.tools["eridian_fleet_action"]; ok || len(rRemote.tools) >= len(remote.tools) {
		t.Errorf("cluster.read grant lists %d tools including writes", len(rRemote.tools))
	}

	// The guide works over the remote transport and reports availability
	// from the grant.
	_, text := callTool(t, reader.cs, "eridian_help", map[string]any{"tool": "eridian_fleet_action"})
	var page mcpguide.HelpOutput
	if err := json.Unmarshal([]byte(text), &page); err != nil || page.Tool == nil || page.Tool.Available || !slices.Contains(page.Tool.Missing, "cluster.edit") {
		t.Fatalf("remote help tool page: %v %s", err, text)
	}
	_, text = callTool(t, full.cs, "eridian_help", map[string]any{"key": "transport.concurrency"})
	if err := json.Unmarshal([]byte(text), &page); err != nil || !page.Found || page.Live == nil {
		t.Fatalf("remote help key: %v %s", err, text)
	}
	res, err := full.cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: mcpguide.TopicURI("mcp-remote-setup")})
	if err != nil || !strings.Contains(res.Contents[0].Text, "/mcp") {
		t.Fatalf("remote resource read: %v", err)
	}
}

// TestRemoteClientSamples: the remote sample client configurations point
// at <public_url>/mcp with no token or header, which is the endpoint the
// fixture's OAuth client connects to.
func TestRemoteClientSamples(t *testing.T) {
	files, _ := filepath.Glob("../../docs/mcp-clients/*-remote.json")
	if len(files) < 2 {
		t.Fatalf("remote samples: %v", files)
	}
	f := newFixtureModules(t, nil, mcpmodules.All()...)
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]map[string]map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		var entry map[string]any
		for _, top := range []string{"mcpServers", "servers"} {
			if s, ok := doc[top]["eridian"]; ok {
				entry = s
			}
		}
		if entry == nil || entry["type"] != "http" || len(entry) != 2 {
			t.Fatalf("%s: want exactly type http and url, got %v", file, entry)
		}
		u, err := url.Parse(entry["url"].(string))
		if err != nil || u.Scheme != "https" || u.Host != "eridian.example.net" || u.Path != "/mcp" || u.RawQuery != "" {
			t.Fatalf("%s: url %v", file, entry["url"])
		}
		// Replace the placeholder origin with the fixture's public_url: the
		// result is the endpoint the protected resource metadata names.
		pub, _ := url.Parse(f.srv.URL)
		u.Scheme, u.Host = pub.Scheme, pub.Host
		res, body := f.do(nil, "GET", "/.well-known/oauth-protected-resource/mcp", nil, "")
		var meta struct {
			Resource string `json:"resource"`
		}
		_ = json.Unmarshal(body, &meta)
		if res.StatusCode != 200 || meta.Resource != u.String() {
			t.Errorf("%s: sample endpoint %s, server resource %q", file, u, meta.Resource)
		}
	}
}
