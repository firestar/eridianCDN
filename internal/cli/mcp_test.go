package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
	"eridian/internal/mcpserver"
)

const testToken = "erdk1_" + "0123456789abcdefghijABCDEFGHIJ-_0123456789a"

// fakeController answers the routes the core tools use, checking the
// bearer credential like the real controller.
func fakeController(t *testing.T) *httptest.Server {
	t.Helper()
	now := time.Now().UTC()
	credID, userID := apiv1.NewID(apiv1.PrefixAPICredential), apiv1.NewID(apiv1.PrefixUser)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/version":
			_ = json.NewEncoder(w).Encode(buildinfo.Get())
		case "/healthz":
			_ = json.NewEncoder(w).Encode(apiv1.Health{Schema: apiv1.SchemaHealth, Status: apiv1.HealthOK, Role: apiv1.RoleController})
		case "/api/v1/credential":
			if r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(apiv1.Envelope(apiv1.NewError(apiv1.CodeUnauthenticated, "API credential is invalid, expired or revoked")))
				return
			}
			_ = json.NewEncoder(w).Encode(apiv1.CredentialIdentity{Schema: apiv1.SchemaCredentialIdentity, ServerTime: now,
				Credential: apiv1.APICredential{Schema: apiv1.SchemaAPICredential, ID: credID, UserID: userID,
					Name: "cli test", Permissions: []string{"cluster.read"}, EffectivePermissions: []string{"cluster.read"}, Hint: testToken[len(testToken)-4:],
					State: apiv1.APICredentialActive, CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)},
				User: apiv1.User{Schema: apiv1.SchemaUser, ID: userID, Email: "owner@example.com", DisplayName: "Owner",
					Role: apiv1.UserOwner, Status: apiv1.UserActive}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMCPStdio runs `eridian mcp stdio` with the SDK client on its
// stdin/stdout: stdout carries only the protocol, the credential comes
// from a protected file named by the environment, and stderr never
// contains it.
func TestMCPStdio(t *testing.T) {
	srv := fakeController(t)
	credFile := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(credFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{mcpserver.EnvAPIURL: srv.URL, mcpserver.EnvCredentialFile: credFile}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr syncBuffer
	app := &App{Stdout: outW, Stderr: &stderr, Stdin: inR, Getenv: func(k string) string { return env[k] }}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- app.Run(ctx, []string{"mcp", "stdio"}); outW.Close() }()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "cli-test", Version: "1"}, nil).
		Connect(ctx, &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
	if err != nil {
		t.Fatalf("connect: %v (stderr: %s)", err, stderr.String())
	}
	if got := cs.InitializeResult().ServerInfo.Name; got != "eridian" {
		t.Fatalf("server name %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "eridian_status", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("status: %v %+v", err, res)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var st mcpserver.StatusOutput
	_ = json.Unmarshal(b, &st)
	if !st.Controller.Reachable || !st.Credential.Valid || st.Credential.Source == nil || st.Credential.Source.Name != credFile ||
		st.Controller.Health != "ok" || st.Server.Transport != "stdio" {
		t.Fatalf("status = %s", b)
	}
	if strings.Contains(string(b), testToken) {
		t.Fatal("status leaks the credential")
	}
	cs.Close()
	inW.Close()
	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
	case <-ctx.Done():
		t.Fatal("mcp stdio did not exit when stdin closed")
	}
	if log := stderr.String(); strings.Contains(log, testToken) || !strings.Contains(log, "MCP server ready") {
		t.Fatalf("stderr: %s", log)
	}
}

// TestMCPClientSamples runs `eridian mcp stdio` exactly as each stdio
// sample in docs/mcp-clients configures it (command, arguments,
// environment), with the placeholders replaced by a fake controller and a
// protected credential file, and reads the guide over it.
func TestMCPClientSamples(t *testing.T) {
	files, _ := filepath.Glob("../../docs/mcp-clients/*-stdio.json")
	if len(files) < 2 {
		t.Fatalf("stdio samples: %v", files)
	}
	srv := fakeController(t)
	credFile := filepath.Join(t.TempDir(), "mcp.credential")
	if err := os.WriteFile(credFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{mcpserver.EnvAPIURL: true, mcpserver.EnvCredentialFile: true, mcpserver.EnvCAFile: true}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]map[string]struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		entry, ok := doc["mcpServers"]["eridian"]
		if !ok {
			entry, ok = doc["servers"]["eridian"]
		}
		if !ok || entry.Command != "eridian" || (entry.Type != "" && entry.Type != "stdio") {
			t.Fatalf("%s: entry %+v", file, entry)
		}
		env := map[string]string{}
		for k, v := range entry.Env {
			if !known[k] {
				t.Fatalf("%s: variable %s is not a credential-free MCP setting", file, k)
			}
			env[k] = v
		}
		if env[mcpserver.EnvAPIURL] != "https://eridian.example.net" || !strings.HasSuffix(env[mcpserver.EnvCredentialFile], "/mcp.credential") {
			t.Fatalf("%s: placeholders changed: %v", file, env)
		}
		env[mcpserver.EnvAPIURL], env[mcpserver.EnvCredentialFile] = srv.URL, credFile

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var stderr syncBuffer
		app := &App{Stdout: outW, Stderr: &stderr, Stdin: inR, Getenv: func(k string) string { return env[k] }}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		done := make(chan int, 1)
		go func() { done <- app.Run(ctx, entry.Args); outW.Close() }()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "sample", Version: "1"}, nil).Connect(ctx, &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
		if err != nil {
			t.Fatalf("%s: connect: %v (stderr: %s)", file, err, stderr.String())
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "eridian_help", Arguments: map[string]any{"tool": "eridian_fleet_list"}})
		if err != nil || res.IsError {
			t.Fatalf("%s: help: %v %+v", file, err, res)
		}
		var page struct {
			Tool struct {
				Available bool `json:"available"`
			} `json:"tool"`
		}
		b, _ = json.Marshal(res.StructuredContent)
		if json.Unmarshal(b, &page) != nil || !page.Tool.Available {
			t.Errorf("%s: fleet_list page for a cluster.read credential: %s", file, b)
		}
		rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "eridian://guide/topics/mcp-stdio-setup"})
		if err != nil || !strings.Contains(rr.Contents[0].Text, mcpserver.EnvCredentialFile) {
			t.Errorf("%s: setup resource: %v", file, err)
		}
		cs.Close()
		inW.Close()
		if code := <-done; code != ExitOK {
			t.Errorf("%s: exit %d: %s", file, code, stderr.String())
		}
		cancel()
		if strings.Contains(stderr.String(), testToken) {
			t.Errorf("%s: stderr leaks the credential", file)
		}
	}
}

func TestMCPStdioConfigErrors(t *testing.T) {
	for _, c := range []struct {
		args []string
		env  map[string]string
		want int
		msg  string
	}{
		{[]string{"mcp"}, nil, ExitUsage, "want stdio"},
		{[]string{"mcp", "serve"}, nil, ExitUsage, "want stdio"},
		{[]string{"mcp", "stdio", "extra"}, nil, ExitUsage, ""},
		{[]string{"mcp", "stdio"}, nil, ExitConfig, mcpserver.EnvAPIURL},
		{[]string{"mcp", "stdio", "--url", "http://203.0.113.7:7400"}, nil, ExitConfig, "must use https"},
		{[]string{"mcp", "stdio", "--url", "https://ctl.example.net", "--ca-file", "/nonexistent.pem"}, nil, ExitConfig, "CA file"},
	} {
		var o, e syncBuffer
		app := &App{Stdout: &o, Stderr: &e, Stdin: strings.NewReader(""), Getenv: func(k string) string { return c.env[k] }}
		if code := app.Run(context.Background(), c.args); code != c.want || !strings.Contains(e.String(), c.msg) || o.String() != "" {
			t.Errorf("%v: exit %d stderr %q stdout %q", c.args, code, e.String(), o.String())
		}
	}
}
