package winsvc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
)

func TestRotatingFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs", "m.log")
	r, err := OpenRotatingFile(p, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	line := strings.Repeat("x", 40) + "\n"
	for i := 0; i < 10; i++ {
		if _, err := r.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{p, p + ".1", p + ".2"} {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
		if st.Size() > 100 {
			t.Errorf("%s is %d bytes, over limit", f, st.Size())
		}
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Error("kept more rotations than Keep")
	}
}

func TestConfigure(t *testing.T) {
	dir := t.TempDir()
	o := ConfigureOptions{
		Path: filepath.Join(dir, "meridian.json"), DataDir: filepath.Join(dir, "data"),
		Roles:         []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
		ControllerURL: "https://ctl.example.internal:7404", EdgeListen: ":9000",
	}
	if o.DataDir == "" || !filepath.IsAbs(o.DataDir) {
		t.Skip("temp dir not absolute")
	}
	written, err := Configure(o)
	if err != nil || !written {
		t.Fatalf("first write: %v %v", written, err)
	}
	cfg, err := config.Load(o.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Has(apiv1.RoleEdge) || cfg.Edge.Listen != ":9000" || cfg.ControllerURL != o.ControllerURL || cfg.Controller != nil {
		t.Errorf("unexpected config: %+v", cfg)
	}
	// Repair keeps operator edits.
	if err := os.WriteFile(o.Path, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	if written, err := Configure(o); err != nil || written {
		t.Fatalf("second write: %v %v", written, err)
	}
	if b, _ := os.ReadFile(o.Path); string(b) != "edited" {
		t.Error("existing config was overwritten")
	}
	o.Overwrite = true
	if written, err := Configure(o); err != nil || !written {
		t.Fatalf("overwrite: %v %v", written, err)
	}
}
func TestConfigureRollbackCreated(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "meridian.json")
	marker := p + CreatedMarkerSuffix
	exists := func(f string) bool { _, err := os.Stat(f); return err == nil }
	o := ConfigureOptions{Path: p, DataDir: filepath.Join(dir, "data"), Roles: []apiv1.Role{apiv1.RoleAgent}, ControllerURL: "https://typo.invalid:7404"}
	if !filepath.IsAbs(o.DataDir) {
		t.Skip("temp dir not absolute")
	}
	// Fresh install creates config + marker; rollback removes both.
	if w, err := Configure(o); err != nil || !w || !exists(marker) {
		t.Fatalf("fresh: %v %v marker=%v", w, err, exists(marker))
	}
	if rm, err := RollbackCreated(p); err != nil || !rm || exists(p) || exists(marker) {
		t.Fatalf("rollback: %v %v cfg=%v marker=%v", rm, err, exists(p), exists(marker))
	}
	// Retry with the corrected URL writes it (no stale file kept).
	o.ControllerURL = "https://ctl.example.internal:7404"
	if w, err := Configure(o); err != nil || !w {
		t.Fatalf("retry: %v %v", w, err)
	}
	if cfg, err := config.Load(p, nil); err != nil || cfg.ControllerURL != o.ControllerURL {
		t.Fatalf("retry config: %v %+v", err, cfg)
	}
	// Commit drops the marker; a later rollback keeps the file.
	if err := CommitCreated(p); err != nil || exists(marker) {
		t.Fatalf("commit: %v marker=%v", err, exists(marker))
	}
	if rm, err := RollbackCreated(p); err != nil || rm || !exists(p) {
		t.Fatalf("rollback after commit: %v %v cfg=%v", rm, err, exists(p))
	}
	// Pre-existing file with a stale marker: Configure keeps it and clears
	// the marker, so rollback of this transaction keeps preserved data.
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if w, err := Configure(o); err != nil || w || exists(marker) {
		t.Fatalf("kept: %v %v marker=%v", w, err, exists(marker))
	}
	if rm, err := RollbackCreated(p); err != nil || rm || !exists(p) {
		t.Fatalf("rollback preserved: %v %v cfg=%v", rm, err, exists(p))
	}
	// Overwrite of an existing file is not "created", and clears a stale marker.
	o.Overwrite = true
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if w, err := Configure(o); err != nil || !w || exists(marker) {
		t.Fatalf("overwrite: %v %v marker=%v", w, err, exists(marker))
	}
	if rm, err := RollbackCreated(p); err != nil || rm || !exists(p) {
		t.Fatalf("rollback overwritten: %v %v cfg=%v", rm, err, exists(p))
	}
}


func TestConfigureRejects(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.json")
	if _, err := Configure(ConfigureOptions{Path: p, Roles: []apiv1.Role{apiv1.RoleController}, ControllerURL: "https://c:1"}); err == nil {
		t.Error("controller role accepted")
	}
	if _, err := Configure(ConfigureOptions{Path: p, Roles: []apiv1.Role{apiv1.RoleAgent}, ControllerURL: "http://c:1"}); err == nil {
		t.Error("non-https controller URL accepted")
	}
	if _, err := Configure(ConfigureOptions{Path: p}); err == nil {
		t.Error("no roles accepted")
	}
}
