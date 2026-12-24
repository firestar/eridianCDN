package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
	"eridian/internal/licenses"
)

// syncBuffer is a goroutine-safe bytes.Buffer.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var o, e syncBuffer
	code = (&App{Stdout: &o, Stderr: &e}).Run(context.Background(), args)
	return code, o.String(), e.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := run(t, "version")
	if code != ExitOK || !strings.HasPrefix(out, "eridian "+buildinfo.DevVersion) || !strings.Contains(out, "api v1") {
		t.Fatalf("version: %d %q", code, out)
	}
	code, out, _ = run(t, "version", "--json")
	var v apiv1.VersionInfo
	if code != ExitOK || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("version --json: %d %q", code, out)
	}
	if v.Schema != apiv1.SchemaVersion || v.APIVersion != "v1" || v.Version == "" || v.GoVersion == "" || len(v.Schemas) == 0 {
		t.Errorf("version json incomplete: %+v", v)
	}
	if code, _, _ := run(t, "version", "extra"); code != ExitUsage {
		t.Error("extra arg accepted")
	}
}

func TestLicenses(t *testing.T) {
	code, out, _ := run(t, "licenses")
	if code != ExitOK || out != licenses.Summary+licenses.Notices || !strings.Contains(out, "modernc.org/sqlite ") || !strings.Contains(out, "react-dom ") {
		t.Fatalf("licenses: %d, %d bytes", code, len(out))
	}
	if code, _, _ := run(t, "licenses", "extra"); code != ExitUsage {
		t.Error("extra arg accepted")
	}
}

func TestUsage(t *testing.T) {
	if code, out, _ := run(t, "help"); code != ExitOK || !strings.Contains(out, "eridian run") || strings.Contains(strings.ToLower(out), "m"+"eridian") {
		t.Errorf("help: %d", code)
	}
	for _, args := range [][]string{nil, {"bogus"}, {"config"}, {"config", "nope"}, {"run", "--nope"}, {"run", "--role", "proxy"}} {
		if code, _, _ := run(t, args...); code != ExitUsage {
			t.Errorf("%v: exit %d, want %d", args, code, ExitUsage)
		}
	}
}

func TestConfigExampleValidates(t *testing.T) {
	code, out, _ := run(t, "config", "example", "--role", "agent,edge")
	if code != ExitOK {
		t.Fatal(code)
	}
	// Point data_dir at a temp dir so the file is valid on any host.
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	m["data_dir"] = t.TempDir()
	b, _ := json.Marshal(m)
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, b, 0o600)

	code, out, errOut := run(t, "config", "validate", "--config", p)
	if code != ExitOK || !strings.Contains(out, "valid (roles: agent,edge)") {
		t.Fatalf("validate: %d %q %q", code, out, errOut)
	}
}

func TestConfigValidateFailures(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(p, []byte(`{"schema":"eridian.config/v1","roles":["edge"],"data_dir":"rel","edge":{"listen":"x"}}`), 0o600)

	code, _, errOut := run(t, "config", "validate", "--config", p)
	if code != ExitConfig || !strings.Contains(errOut, "data_dir") || !strings.Contains(errOut, "edge.listen") {
		t.Fatalf("text: %d %q", code, errOut)
	}

	code, out, _ := run(t, "config", "validate", "--config", p, "--json")
	var res struct {
		Valid    bool
		Problems []struct{ Field, Message string }
	}
	if code != ExitConfig || json.Unmarshal([]byte(out), &res) != nil || res.Valid || len(res.Problems) < 3 {
		t.Fatalf("json: %d %q", code, out)
	}

	code, _, errOut = run(t, "config", "validate", "--config", filepath.Join(t.TempDir(), "missing.json"))
	if code != ExitConfig || !strings.Contains(errOut, "missing.json") {
		t.Fatalf("missing: %d %q", code, errOut)
	}

	if code, _, _ := run(t, "run", "--config", p); code != ExitConfig {
		t.Fatalf("run with bad config: %d", code)
	}

	// ERIDIAN_CONFIG supplies the default path.
	t.Setenv(EnvConfig, p)
	if code, _, _ := run(t, "config", "validate"); code != ExitConfig {
		t.Fatalf("env path not used: %d", code)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestRunAllRolesGracefulShutdown runs every role in one process, checks
// each listener answers, then cancels and expects a clean exit.
func TestRunAllRolesGracefulShutdown(t *testing.T) {
	ctlAddr, lookupAddr, edgeAddr, agentAddr := freePort(t), freePort(t), freePort(t), freePort(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := fmt.Sprintf(`{
  "schema": "eridian.config/v1",
  "roles": ["controller", "agent", "lookup", "edge"],
  "data_dir": %q,
  "shutdown_timeout": "5s",
  "log": {"level": "debug", "format": "json"},
  "controller": {"listen": %q},
  "agent": {"listen": %q},
  "lookup": {"listen": %q},
  "edge": {"listen": %q}
}`, dataDir, ctlAddr, agentAddr, lookupAddr, edgeAddr)
	p := filepath.Join(t.TempDir(), "eridian.json")
	os.WriteFile(p, []byte(cfg), 0o600)

	var stdout, stderr syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("process log:\n%s", stderr.String())
		}
	})
	go func() { done <- (&App{Stdout: &stdout, Stderr: &stderr}).Run(ctx, []string{"run", "--config", p}) }()

	for role, addr := range map[apiv1.Role]string{apiv1.RoleController: ctlAddr, apiv1.RoleAgent: agentAddr, apiv1.RoleLookup: lookupAddr, apiv1.RoleEdge: edgeAddr} {
		var h apiv1.Health
		waitJSON(t, "http://"+addr+"/healthz", http.StatusOK, &h)
		if h.Role != role || h.Status != apiv1.HealthOK || h.Schema != apiv1.SchemaHealth {
			t.Errorf("%s health: %+v", role, h)
		}
	}
	var v apiv1.VersionInfo
	waitJSON(t, "http://"+ctlAddr+"/api/v1/version", http.StatusOK, &v)
	if v.APIVersion != "v1" {
		t.Errorf("version: %+v", v)
	}
	var env apiv1.ErrorEnvelope
	// Protected API routes (and unknown ones) need a session.
	waitJSON(t, "http://"+ctlAddr+"/api/v1/nope", http.StatusUnauthorized, &env)
	if env.Error == nil || env.Error.Code != apiv1.CodeUnauthenticated {
		t.Errorf("typed 401: %+v", env)
	}
	// First boot: setup is open and a single-use token waits in the data dir.
	var setup apiv1.SetupStatus
	waitJSON(t, "http://"+ctlAddr+"/api/v1/setup", http.StatusOK, &setup)
	if setup.Schema != apiv1.SchemaSetupStatus || setup.Bootstrapped {
		t.Errorf("setup status: %+v", setup)
	}
	// Edge serves nothing until a service is published.
	waitJSON(t, "http://"+edgeAddr+"/some/file", http.StatusNotFound, &env)

	for _, sub := range []string{"controller", "node"} {
		if fi, err := os.Stat(filepath.Join(dataDir, sub)); err != nil || !fi.IsDir() {
			t.Errorf("data dir %s not prepared: %v", sub, err)
		}
	}
	// The controller writes the token just after its API starts listening:
	// wait for it rather than racing the first request.
	tokenPath := filepath.Join(dataDir, "controller", "bootstrap-token")
	var fi os.FileInfo
	var err error
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if fi, err = os.Stat(tokenPath); err == nil {
			break
		}
	}
	if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("bootstrap token file: %v %v", fi, err)
	}

	cancel()
	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("exit %d\n%s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not shut down")
	}
	logs := stderr.String()
	for _, want := range []string{`"msg":"shutdown complete"`, `"msg":"eridian stopped"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("log missing %s", want)
		}
	}
	// Stop order is reverse of start: edge first, controller last.
	edgeStop := strings.Index(logs, `"msg":"stopped","service":"edge.http"`)
	ctlStop := strings.Index(logs, `"msg":"stopped","service":"controller.api"`)
	if edgeStop < 0 || ctlStop < 0 || edgeStop > ctlStop {
		t.Errorf("stop order wrong: edge at %d, controller at %d", edgeStop, ctlStop)
	}
	if _, err := http.Get("http://" + ctlAddr + "/healthz"); err == nil {
		t.Error("controller still listening after shutdown")
	}
}

func TestRunStartupFailure(t *testing.T) {
	// Occupy the port so the controller listener fails to bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := fmt.Sprintf(`{"schema":"eridian.config/v1","roles":["controller"],"data_dir":%q,"controller":{"listen":%q}}`,
		t.TempDir(), ln.Addr().String())
	p := filepath.Join(t.TempDir(), "eridian.json")
	os.WriteFile(p, []byte(cfg), 0o600)
	code, _, errOut := run(t, "run", "--config", p)
	if code != ExitError || !strings.Contains(errOut, "controller.api") {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

func waitJSON(t *testing.T, url string, status int, v any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == status {
				if err := json.Unmarshal(body, v); err != nil {
					t.Fatalf("%s: %v: %s", url, err, body)
				}
				return
			}
			err = fmt.Errorf("status %d: %s", resp.StatusCode, body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", url, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
