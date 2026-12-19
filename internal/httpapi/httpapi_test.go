package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func startServer(t *testing.T, h http.Handler, drain time.Duration) (*Server, context.CancelFunc, chan error) {
	t.Helper()
	s := &Server{Label: "test", Addr: "127.0.0.1:0", Handler: h, Drain: drain}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for s.BoundAddr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s, cancel, done
}

func TestDrainCompletesInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		io.WriteString(w, "finished")
	})
	s, cancel, done := startServer(t, h, 5*time.Second)

	got := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + s.BoundAddr().String() + "/")
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got <- string(b)
	}()
	<-entered
	cancel()
	select {
	case <-done:
		t.Fatal("Run returned before in-flight request finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if body := <-got; body != "finished" {
		t.Fatalf("in-flight request: %q", body)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestDrainDeadlineForcesClose(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	s, cancel, done := startServer(t, h, 100*time.Millisecond)
	go http.Get("http://" + s.BoundAddr().String() + "/")
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want deadline error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drain deadline not enforced")
	}
}

func TestHealthStates(t *testing.T) {
	h := NewHealth(apiv1.RoleEdge)
	for _, c := range []struct {
		status string
		code   int
	}{{apiv1.HealthStarting, 503}, {apiv1.HealthOK, 200}, {apiv1.HealthStopping, 503}} {
		h.Set(c.status)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		var body apiv1.Health
		json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Status != c.status || body.Role != apiv1.RoleEdge {
			t.Errorf("%s: %d %+v", c.status, rec.Code, body)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/healthz", nil))
	if rec.Code != 400 || rec.Header().Get("Allow") == "" {
		t.Errorf("POST: %d", rec.Code)
	}
}

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, apiv1.NewError(apiv1.CodeRevisionMismatch, "stale"))
	var env apiv1.ErrorEnvelope
	json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != 412 || env.Schema != apiv1.SchemaError || env.Error.Code != apiv1.CodeRevisionMismatch {
		t.Errorf("%d %+v", rec.Code, env)
	}
	rec = httptest.NewRecorder()
	WriteError(rec, errors.New("secret internals"))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("internal leak: %d %s", rec.Code, rec.Body)
	}
}

func TestListenFailure(t *testing.T) {
	s, cancel, _ := startServer(t, http.NotFoundHandler(), time.Second)
	defer cancel()
	dup := &Server{Label: "dup", Addr: s.BoundAddr().String(), Handler: http.NotFoundHandler()}
	if err := dup.Run(context.Background()); err == nil {
		t.Fatal("binding a used port should fail")
	}
}
