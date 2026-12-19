//go:build !windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary act as the meridian executable when
// MERIDIAN_TEST_AS_MAIN is set, so tests exercise real process signals
// without a separate go build.
func TestMain(m *testing.M) {
	if os.Getenv("MERIDIAN_TEST_AS_MAIN") == "1" {
		os.Args = append([]string{"meridian"}, os.Args[1:]...)
		main()
		return
	}
	os.Exit(m.Run())
}

func meridian(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "MERIDIAN_TEST_AS_MAIN=1")
	return cmd
}

func TestSIGTERMGracefulShutdown(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			ln, _ := net.Listen("tcp", "127.0.0.1:0")
			addr := ln.Addr().String()
			ln.Close()
			cfg := fmt.Sprintf(`{"schema":"meridian.config/v1","roles":["controller"],"data_dir":%q,"shutdown_timeout":"5s","controller":{"listen":%q}}`,
				t.TempDir(), addr)
			p := filepath.Join(t.TempDir(), "meridian.json")
			os.WriteFile(p, []byte(cfg), 0o600)

			var stderr bytes.Buffer
			cmd := meridian("run", "--config", p)
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				resp, err := http.Get("http://" + addr + "/healthz")
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode == 200 {
						break
					}
				}
				if time.Now().After(deadline) {
					cmd.Process.Kill()
					t.Fatalf("never healthy: %v\n%s", err, stderr.String())
				}
				time.Sleep(20 * time.Millisecond)
			}
			cmd.Process.Signal(sig)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("exit: %v\n%s", err, stderr.String())
				}
			case <-time.After(10 * time.Second):
				cmd.Process.Kill()
				t.Fatal("no exit after signal")
			}
			for _, want := range []string{"shutdown requested", "shutdown complete", "meridian stopped"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("missing %q in log:\n%s", want, stderr.String())
				}
			}
		})
	}
}

func TestExitCodes(t *testing.T) {
	cases := []struct {
		args []string
		code int
	}{
		{[]string{"version"}, 0},
		{[]string{"bogus"}, 2},
		{[]string{"config", "validate", "--config", "/nonexistent/meridian.json"}, 3},
	}
	for _, c := range cases {
		err := meridian(c.args...).Run()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != c.code {
			t.Errorf("%v: exit %d, want %d", c.args, code, c.code)
		}
	}
}
