package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

func remoteConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	c := Example([]apiv1.Role{apiv1.RoleController})
	c.DataDir = filepath.Join(dir, "data")
	c.Controller.NodeListen = "0.0.0.0:7404"
	c.Controller.RemoteEnroll = &RemoteEnroll{
		PackageDir:  filepath.Join(dir, "packages"),
		TrustedKeys: []string{"ed25519:" + base64.StdEncoding.EncodeToString(pub)},
		Credentials: []RemoteCredential{
			{Name: "deploy", Kind: CredSSHKey, User: "deploy", KeyFile: filepath.Join(dir, "id_ed25519")},
			{Name: "win", Kind: CredWinRMBasic, User: "Administrator", PasswordFile: filepath.Join(dir, "win.pass")},
		},
		Targets: []RemoteTarget{
			{Name: "sfo-07", Transport: apiv1.RemoteSSH, Address: "10.0.7.7:22", HostKey: "SHA256:" + strings.Repeat("A", 43),
				Credential: "deploy", OS: "linux", Arch: "amd64", Package: "eridian_1.0.0_amd64.deb", Become: "sudo"},
			{Name: "win-01", Transport: apiv1.RemoteWinRM, Address: "10.0.8.1:5986", HostKey: "sha256:" + strings.Repeat("ab", 32),
				Credential: "win", Package: "Eridian-Node-1.0.0-x64.msi", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}},
			{Name: "edge-pre", Transport: apiv1.RemoteAgent, Address: "edge.example:7405", HostKey: "sha256:" + strings.Repeat("cd", 32)},
		},
	}
	return c
}

func TestRemoteEnrollConfigValid(t *testing.T) {
	c := remoteConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	back, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := back.Validate(); err != nil {
		t.Fatal(err)
	}
	tg, cred, ok := back.Controller.RemoteEnroll.Target("sfo-07")
	if !ok || cred == nil || cred.Name != "deploy" || tg.Address != "10.0.7.7:22" {
		t.Fatalf("lookup: %+v %+v", tg, cred)
	}
	if tg, cred, ok := back.Controller.RemoteEnroll.Target("edge-pre"); !ok || cred != nil || tg.Transport != apiv1.RemoteAgent {
		t.Fatal("agent target has no credential")
	}
	if _, _, ok := back.Controller.RemoteEnroll.Target("nope"); ok {
		t.Fatal("unknown target found")
	}
}

func TestRemoteEnrollConfigProblems(t *testing.T) {
	cases := map[string]struct {
		mut   func(r *RemoteEnroll)
		field string
	}{
		"ssh host key":       {func(r *RemoteEnroll) { r.Targets[0].HostKey = "aa:bb" }, "controller.remote_enroll.targets[0].host_key"},
		"winrm host key":     {func(r *RemoteEnroll) { r.Targets[1].HostKey = "SHA256:x" }, "controller.remote_enroll.targets[1].host_key"},
		"agent host key":     {func(r *RemoteEnroll) { r.Targets[2].HostKey = "" }, "controller.remote_enroll.targets[2].host_key"},
		"unknown credential": {func(r *RemoteEnroll) { r.Targets[0].Credential = "missing" }, "controller.remote_enroll.targets[0].credential"},
		"wrong cred kind":    {func(r *RemoteEnroll) { r.Targets[0].Credential = "win" }, "controller.remote_enroll.targets[0].credential"},
		"agent with cred":    {func(r *RemoteEnroll) { r.Targets[2].Credential = "deploy" }, "controller.remote_enroll.targets[2].credential"},
		"package path":       {func(r *RemoteEnroll) { r.Targets[0].Package = "../x.deb" }, "controller.remote_enroll.targets[0].package"},
		"package type":       {func(r *RemoteEnroll) { r.Targets[1].Package = "x.deb" }, "controller.remote_enroll.targets[1].package"},
		"duplicate target":   {func(r *RemoteEnroll) { r.Targets[1].Name = "sfo-07" }, "controller.remote_enroll.targets[1].name"},
		"address":            {func(r *RemoteEnroll) { r.Targets[0].Address = "10.0.7.7" }, "controller.remote_enroll.targets[0].address"},
		"transport":          {func(r *RemoteEnroll) { r.Targets[0].Transport = "telnet" }, "controller.remote_enroll.targets[0].transport"},
		"become winrm":       {func(r *RemoteEnroll) { r.Targets[1].Become = "sudo" }, "controller.remote_enroll.targets[1].become"},
		"controller role":    {func(r *RemoteEnroll) { r.Targets[1].Roles = []apiv1.Role{apiv1.RoleController} }, "controller.remote_enroll.targets[1].roles[0]"},
		"platform":           {func(r *RemoteEnroll) { r.Targets[0].OS = "windows" }, "controller.remote_enroll.targets[0].os"},
		"relative key file":  {func(r *RemoteEnroll) { r.Credentials[0].KeyFile = "id_ed25519" }, "controller.remote_enroll.credentials[0].key_file"},
		"missing password":   {func(r *RemoteEnroll) { r.Credentials[1].PasswordFile = "" }, "controller.remote_enroll.credentials[1].password_file"},
		"credential kind":    {func(r *RemoteEnroll) { r.Credentials[1].Kind = "plaintext" }, "controller.remote_enroll.credentials[1].kind"},
		"trusted key":        {func(r *RemoteEnroll) { r.TrustedKeys = []string{"rsa:abc"} }, "controller.remote_enroll.trusted_keys[0]"},
		"no trusted keys":    {func(r *RemoteEnroll) { r.TrustedKeys = nil }, "controller.remote_enroll.trusted_keys"},
		"no package dir":     {func(r *RemoteEnroll) { r.PackageDir = "" }, "controller.remote_enroll.package_dir"},
		"network":            {func(r *RemoteEnroll) { r.Targets[0].Network = "wan" }, "controller.remote_enroll.targets[0].network"},
		"control listen":     {func(r *RemoteEnroll) { r.Targets[0].ControlListen = "7405" }, "controller.remote_enroll.targets[0].control_listen"},
		"lan agent control":  {func(r *RemoteEnroll) { r.Targets[2].ControlListen = "edge.example:7406" }, "controller.remote_enroll.targets[2].control_listen"},
		"concurrency":        {func(r *RemoteEnroll) { r.Concurrency = 1000 }, "controller.remote_enroll.concurrency"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := remoteConfig(t)
			tc.mut(c.Controller.RemoteEnroll)
			p := problems(t, c.Validate())
			if _, ok := p[tc.field]; !ok {
				t.Fatalf("want problem at %s, got %v", tc.field, p)
			}
		})
	}
}

// TestRetiredCallbackURLIsIgnored (card PD4): old files with
// remote_enroll.callback_url still load; nothing needs it and targets
// validate without it.
func TestRetiredCallbackURLIsIgnored(t *testing.T) {
	c := remoteConfig(t)
	c.Controller.RemoteEnroll.LegacyCallbackURL = "http://not-even-https.example"
	c.Controller.RemoteEnroll.Targets[0].Network = apiv1.RemoteElsewhere
	c.Controller.RemoteEnroll.Targets[2].Network = apiv1.RemoteElsewhere
	c.Controller.RemoteEnroll.Targets[2].ControlListen = "edge.example:7406"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	if _, err := Parse(b); err != nil {
		t.Fatalf("a file with callback_url must still load: %v", err)
	}
}

func TestAcceptEnrollmentConfig(t *testing.T) {
	c := Example([]apiv1.Role{apiv1.RoleAgent})
	c.DataDir = t.TempDir()
	c.ControllerURL = "https://ctl.example:7404"
	c.AcceptEnrollment = &AcceptEnrollment{Listen: "0.0.0.0:7405", ControllerCA: "sha256:" + strings.Repeat("ef", 32)}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.AcceptEnrollment.ControllerCA = "nope"
	c.AcceptEnrollment.Listen = ""
	p := problems(t, c.Validate())
	if _, ok := p["accept_enrollment.controller_ca"]; !ok {
		t.Fatalf("%v", p)
	}
	if _, ok := p["accept_enrollment.listen"]; !ok {
		t.Fatalf("%v", p)
	}
	ctl := Example([]apiv1.Role{apiv1.RoleController})
	ctl.DataDir = t.TempDir()
	ctl.AcceptEnrollment = &AcceptEnrollment{Listen: "0.0.0.0:7405", ControllerCA: "sha256:" + strings.Repeat("ef", 32)}
	if _, ok := problems(t, ctl.Validate())["accept_enrollment"]; !ok {
		t.Fatal("accept_enrollment needs a node role")
	}
}
