package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// TestFirstBootSurvivesRestart runs a real controller twice over one data
// directory: the first run issues a bootstrap token file, the owner is
// created with it and signs in; after a restart the session, the owner and
// the closed setup persist and no new token appears.
func TestFirstBootSurvivesRestart(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	addr := freePort(t)
	p := filepath.Join(t.TempDir(), "meridian.json")
	os.WriteFile(p, []byte(fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,
		"shutdown_timeout":"5s","controller":{"listen":%q}}`, dataDir, addr)), 0o600)
	tokenFile := filepath.Join(dataDir, "controller", "bootstrap-token")
	base := "http://" + addr

	start := func() (stop func()) {
		var stderr syncBuffer
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- (&App{Stdout: io.Discard, Stderr: &stderr}).Run(ctx, []string{"run", "--config", p}) }()
		var h apiv1.Health
		waitJSON(t, base+"/healthz", http.StatusOK, &h)
		return func() {
			cancel()
			if code := <-done; code != ExitOK {
				t.Fatalf("exit %d\n%s", code, stderr.String())
			}
		}
	}
	post := func(path string, body any, cookie *http.Cookie) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}

	stop := start()
	var token []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if token, err = os.ReadFile(tokenFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bootstrap token file: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	setup := apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@example.com", DisplayName: "Owner", Password: "first boot password"}
	res := post("/api/v1/setup/owner", setup, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("setup: %d", res.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "meridian_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Fatalf("token file kept after setup: %v", err)
	}
	if res := post("/api/v1/setup/owner", setup, nil); res.StatusCode != http.StatusConflict {
		t.Fatalf("replay: %d", res.StatusCode)
	}
	stop()

	stop = start()
	defer stop()
	req, _ := http.NewRequest("GET", base+"/api/v1/session", nil)
	req.AddCookie(cookie)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sess apiv1.Session
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || apiv1.Decode(b, apiv1.SchemaSession, &sess) != nil || sess.User.Role != apiv1.UserOwner {
		t.Fatalf("session after restart: %d %s", r.StatusCode, b)
	}
	var st apiv1.SetupStatus
	waitJSON(t, base+"/api/v1/setup", http.StatusOK, &st)
	if !st.Bootstrapped {
		t.Fatal("setup reopened after restart")
	}
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Fatal("token reissued after restart")
	}
	if res := post("/api/v1/setup/owner", setup, nil); res.StatusCode != http.StatusConflict {
		t.Fatalf("replay after restart: %d", res.StatusCode)
	}
	login := apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "first boot password"}
	if res := post("/api/v1/session", login, nil); res.StatusCode != http.StatusCreated {
		t.Fatalf("login after restart: %d", res.StatusCode)
	}
}
