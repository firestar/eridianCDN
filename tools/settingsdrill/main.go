// Command settingsdrill drives the runtime-settings upgrade drill (card
// ST6) inside the real systemd package harness
// (scripts/test-packages/systemd/host-settings.sh). It talks only to the
// controller on 127.0.0.1 and never reaches the network.
//
//	settingsdrill write-config --base <example.json> --out <eridian.json> --aux <dir>
//	    fully populated configuration (cloud, smtp, acme, mcp, remote_enroll,
//	    edge, agent, origin credentials, log, shutdown) plus the files it names
//	settingsdrill setup --token <bootstrap-token file>
//	    owner, cluster name, single-host join, approve the local server
//	settingsdrill verify-import --config <eridian.json>
//	    every file value imported once (cluster document revision 1 by
//	    system:import, node override, listen document), effective values
//	    equal the file, nothing shadowed, file credentials listed
//	settingsdrill shadow
//	    console changes (cluster smtp.timeout, server log.level): the file
//	    values are reported as shadowed seeds
//	settingsdrill verify-file
//	    a release without runtime settings (downgrade) serves with the file:
//	    login, approved server, remote MCP from the file's mcp.enabled
//	settingsdrill callback-seed
//	    (card PD6, on 1.0.2) the cluster document stores the old
//	    cloud.callback_url and remote.callback_url settings
//	settingsdrill callback-verify
//	    (card PD6, after the upgrade) both keys are gone from the stored
//	    and effective settings, nothing is suggested, and the document
//	    can be changed again
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

const (
	base     = "http://127.0.0.1:7400"
	email    = "owner@example.invalid"
	password = "settings drill password"
)

func main() {
	if len(os.Args) < 2 {
		fail("usage: settingsdrill write-config|setup|verify-import|shadow|verify-file [flags]")
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	baseCfg := fs.String("base", "", "example configuration to extend")
	out := fs.String("out", "", "configuration to write")
	aux := fs.String("aux", "", "directory for the files the configuration names")
	token := fs.String("token", "", "bootstrap token file")
	cfgPath := fs.String("config", "/etc/eridian/eridian.json", "configuration file")
	_ = fs.Parse(os.Args[2:])
	var err error
	switch os.Args[1] {
	case "write-config":
		err = writeConfig(*baseCfg, *out, *aux)
	case "setup":
		err = setup(*token)
	case "verify-import":
		err = verifyImport(*cfgPath)
	case "shadow":
		err = shadow()
	case "verify-file":
		err = verifyFile()
	case "callback-seed":
		err = callbackSeed()
	case "callback-verify":
		err = callbackVerify()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err.Error())
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "FAIL:", msg)
	os.Exit(1)
}

func ok(format string, a ...any) { fmt.Printf("ok: "+format+"\n", a...) }

// ---- configuration ----

func writeConfig(basePath, out, aux string) error {
	raw, err := os.ReadFile(basePath)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(aux, "packages"), 0o750); err != nil {
		return err
	}
	write := func(name string, data []byte) string {
		p := filepath.Join(aux, name)
		if err == nil {
			err = os.WriteFile(p, data, 0o640)
		}
		return p
	}
	ca1, ca2 := selfSigned("Drill ACME CA"), selfSigned("Drill SMTP CA")
	acmeCA := write("acme-ca.pem", ca1)
	smtpCA := write("smtp-ca.pem", ca2)
	smtpPass := write("smtp-password", []byte("smtp drill password\n"))
	aws := write("aws.json", []byte(`{"access_key_id":"AKIADRILLEXAMPLE0000","secret_access_key":"drill/secret/key","regions":["us-east-1"]}`+"\n"))
	_, sshKey, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(sshKey)
	key := write("ssh_key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	media := write("media-ro.json", []byte(`{"access_key_id":"AKIAMEDIADRILL000000","secret_access_key":"media/drill/secret"}`+"\n"))
	if err != nil {
		return err
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	ctl := cfg["controller"].(map[string]any)
	ctl["public_url"] = "http://127.0.0.1:7400"
	ctl["allow_origin_networks"] = []string{"10.20.0.0/16"}
	ctl["origin_credentials"] = []any{map[string]any{"name": "media-ro"}}
	ctl["cloud"] = map[string]any{
		// Card PD2: the retired cloud callback_url still loads (ignored, not imported).
		"callback_url": "https://127.0.0.1:7404", "concurrency": 6, "enroll_timeout": "45m",
		"credentials": []any{map[string]any{"name": "aws-drill", "provider": "aws", "file": aws}},
		"packages": []any{map[string]any{"os": "linux", "arch": "amd64", "url": "https://packages.example.invalid/eridian_1.0.1_amd64.deb",
			"sha256": strings.Repeat("ab", 32)}},
	}
	ctl["remote_enroll"] = map[string]any{
		// Card PD4: the retired callback_url still loads (ignored, not imported).
		"callback_url": "https://127.0.0.1:7404", "concurrency": 3, "package_dir": filepath.Join(aux, "packages"),
		"trusted_keys": []string{"ed25519:" + base64.StdEncoding.EncodeToString(pub)},
		"credentials":  []any{map[string]any{"name": "ops-key", "kind": "ssh_key", "user": "deploy", "key_file": key}},
		"targets": []any{map[string]any{"name": "sfo-07", "transport": "ssh", "address": "10.20.0.7:22",
			"host_key": "SHA256:" + strings.Repeat("A", 43), "credential": "ops-key", "os": "linux", "arch": "amd64",
			"package": "eridian_1.0.1_amd64.deb", "roles": []string{"agent", "edge"}, "become": "sudo"}},
	}
	ctl["acme"] = map[string]any{"directory_url": "https://acme.example.invalid/directory", "email": "certs@example.invalid",
		"accept_terms": true, "ca_file": acmeCA}
	ctl["smtp"] = map[string]any{"host": "smtp.example.invalid", "port": 587, "security": "starttls",
		"from": "Eridian <alerts@example.invalid>", "username": "alerts", "password_file": smtpPass,
		"hello_name": "cdn.example.invalid", "ca_file": smtpCA, "timeout": "45s"}
	ctl["mcp"] = map[string]any{"enabled": true, "allowed_origins": []string{"https://claude.example.invalid"},
		"access_token_ttl": "2h", "refresh_token_ttl": "240h", "dynamic_registration": false,
		"clients": []any{map[string]any{"id": "drill-client", "name": "Drill client", "redirect_uris": []string{"http://127.0.0.1:33418/callback"}}}}
	ag := cfg["agent"].(map[string]any)
	ag["advertise"] = "127.0.0.1:7401"
	ag["scan_interval"] = "15m"
	ag["transfer"] = map[string]any{"concurrency": 8, "min_free_bytes": 536870912}
	ed := cfg["edge"].(map[string]any)
	ed["tls_listen"] = ":7443"
	ed["quic_listen"] = ":7443"
	ed["public_https_port"] = 443
	ed["capacity_bytes_per_second"] = 250000000
	ed["allow_origin_networks"] = []string{"10.30.0.0/16"}
	ed["origin_credentials"] = []any{map[string]any{"name": "media-ro", "file": media}}
	ed["cache_max_bytes"] = 2147483648
	cfg["log"] = map[string]any{"level": "warn", "format": "json"}
	cfg["shutdown_timeout"] = "45s"
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(out, append(b, '\n'), 0o640)
}

func selfSigned(cn string) []byte {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// ---- API client ----

type client struct {
	cookie *http.Cookie
	csrf   string
}

type apiErr struct {
	status int
	body   string
}

func (e *apiErr) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }

func (c *client) call(method, path string, body any, rev uint64, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cookie != nil {
		req.AddCookie(c.cookie)
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	if rev > 0 {
		req.Header.Set("If-Match", apiv1.ETag(rev))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	for _, ck := range res.Cookies() {
		if ck.Name == "eridian_session" {
			c.cookie = ck
		}
	}
	if res.StatusCode >= 300 {
		return &apiErr{res.StatusCode, strings.TrimSpace(string(b))}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("%s %s: %v", method, path, err)
		}
	}
	return nil
}

func (c *client) mustCall(method, path string, body any, rev uint64, out any) {
	if err := c.call(method, path, body, rev, out); err != nil {
		fail(fmt.Sprintf("%s %s: %v", method, path, err))
	}
}

func waitReady() error {
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		var c client
		err := c.call("GET", "/api/v1/setup", nil, 0, nil)
		if err == nil {
			return nil
		}
		var ae *apiErr
		if errors.As(err, &ae) && ae.status != http.StatusServiceUnavailable {
			return nil
		}
	}
	return errors.New("controller not ready after 90s")
}

func login() (*client, error) {
	if err := waitReady(); err != nil {
		return nil, err
	}
	c := &client{}
	var sess apiv1.Session
	if err := c.call("POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: email, Password: password}, 0, &sess); err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	c.csrf = sess.CSRFToken
	return c, nil
}

// ---- setup ----

func setup(tokenFile string) error {
	if err := waitReady(); err != nil {
		return err
	}
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	c := &client{}
	var sess apiv1.Session
	c.mustCall("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: email, DisplayName: "Owner", Password: password}, 0, &sess)
	c.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	c.mustCall("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Settings drill"}, 0, &w)
	if !w.LocalNode.Available || !w.NodeListener {
		return fmt.Errorf("single-host setup unavailable: %+v listener=%v", w.LocalNode, w.NodeListener)
	}
	var j apiv1.SetupJoin
	c.mustCall("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost, Name: "drill-01"}, w.Revision, &j)
	n := j.Wizard.Node
	if n == nil {
		return fmt.Errorf("join: no node: %+v", j)
	}
	c.mustCall("POST", "/api/v1/nodes/"+n.ID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: n.Fingerprint}, n.Revision, &apiv1.NodeIdentity{})
	if err := os.WriteFile("/tmp/drill-node-id", []byte(n.ID), 0o644); err != nil {
		return err
	}
	ok("owner, cluster, single-host server %s (%s) joined and approved", n.Name, n.ID)
	return nil
}

func nodeID() (string, error) {
	b, err := os.ReadFile("/tmp/drill-node-id")
	return strings.TrimSpace(string(b)), err
}

// ---- verify import ----

// wantCluster are the cluster keys the drill configuration sets; each must
// be imported (the check below also covers any catalog key with a file
// value, so a new key cannot slip through unverified).
var wantCluster = []string{
	"origins.allow_networks", "origins.credentials",
	"cloud.concurrency", "cloud.enroll_timeout", "cloud.packages",
	"remote.concurrency", "remote.package_dir", "remote.trusted_keys", "remote.targets",
	"acme.directory_url", "acme.email", "acme.accept_terms", "acme.ca_pem",
	"smtp.host", "smtp.port", "smtp.security", "smtp.from", "smtp.username", "smtp.hello_name", "smtp.timeout", "smtp.ca_pem",
	"mcp.enabled", "mcp.allowed_origins", "mcp.access_token_ttl", "mcp.refresh_token_ttl", "mcp.dynamic_registration", "mcp.clients",
}

// wantClusterValues spot-check imported values against what
// write-config wrote (independent of the API's own file_value).
var wantClusterValues = map[string]string{
	"smtp.host": `"smtp.example.invalid"`, "smtp.port": `587`, "smtp.timeout": `"45s"`, "cloud.concurrency": `6`,
	"cloud.enroll_timeout": `"45m"`, "mcp.enabled": `true`, "mcp.dynamic_registration": `false`, "mcp.access_token_ttl": `"2h"`,
	"acme.accept_terms": `true`, "remote.concurrency": `3`, "origins.allow_networks": `["10.20.0.0/16"]`,
}

var wantNode = map[string]string{
	"agent.transfer.concurrency": `8`, "agent.transfer.min_free_bytes": `536870912`,
	"agent.advertise": `"127.0.0.1:7401"`, "edge.capacity_bytes_per_second": `250000000`, "edge.cache_max_bytes": `2147483648`,
	"edge.public_https_port": `443`, "edge.allow_origin_networks": `["10.30.0.0/16"]`, "log.level": `"warn"`, "log.format": `"json"`,
	"shutdown_timeout_seconds": `45`,
}

func eqJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ca, _ := json.Marshal(x)
	cb, _ := json.Marshal(y)
	return bytes.Equal(ca, cb)
}

func verifyImport(cfgPath string) error {
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	c, err := login()
	if err != nil {
		return err
	}
	// Cluster document: revision 1, written by the import, every key.
	var s apiv1.Settings
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		c.mustCall("GET", "/api/v1/settings/cluster", nil, 0, &s)
		if s.Current.Revision > 0 || time.Now().After(deadline) {
			break
		}
	}
	if s.Current.Revision != 1 || s.Current.UpdatedBy != "system:import" {
		return fmt.Errorf("cluster document revision %d by %q, want 1 by system:import", s.Current.Revision, s.Current.UpdatedBy)
	}
	var problems []string
	eff := map[string]apiv1.SettingValue{}
	for _, e := range s.Effective {
		eff[e.Key] = e
	}
	// A file value equal to the built-in default is recorded as imported
	// but not stored (card ST1): the effective value is the same.
	atDefault := 0
	for _, k := range wantCluster {
		if !slices.Contains(s.Imported, k) {
			problems = append(problems, "not imported: "+k)
		}
		if _, ok := s.Current.Values[k]; !ok {
			if e := eff[k]; e.Source == apiv1.SettingSourceDefault && eqJSON(e.Value, e.FileValue) {
				atDefault++
			} else {
				problems = append(problems, "not in revision 1: "+k)
			}
		}
	}
	for k, v := range wantClusterValues {
		if !eqJSON(s.Current.Values[k], []byte(v)) {
			problems = append(problems, fmt.Sprintf("%s = %s, want %s", k, s.Current.Values[k], v))
		}
	}
	withFile := 0
	for _, e := range s.Effective {
		if len(e.FileValue) == 0 {
			continue
		}
		withFile++
		_, stored := s.Current.Values[e.Key]
		wantSrc := apiv1.SettingSourceCluster
		if !stored {
			wantSrc = apiv1.SettingSourceDefault
		}
		if e.Source != wantSrc || !eqJSON(e.Value, e.FileValue) || e.FileShadowed {
			problems = append(problems, fmt.Sprintf("%s effective %s (%s) vs file %s shadowed=%v", e.Key, e.Value, e.Source, e.FileValue, e.FileShadowed))
		}
		if !slices.Contains(s.Imported, e.Key) {
			problems = append(problems, "file value not imported: "+e.Key)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("cluster import:\n  %s", strings.Join(problems, "\n  "))
	}
	ok("cluster settings: revision 1 by system:import, %d keys imported (%d stored, %d equal to the default), %d file values == effective, none shadowed",
		len(s.Imported), len(s.Current.Values), atDefault, withFile)

	// Node override: the local server's file values imported once.
	id, err := nodeID()
	if err != nil {
		return err
	}
	var nv apiv1.NodeAgentSettings
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
		c.mustCall("GET", "/api/v1/nodes/"+id+"/agent-settings", nil, 0, &nv)
		done := nv.File.Reported && len(nv.Override.Imported) >= len(wantNode) && nv.State == apiv1.AgentApplied
		if done || time.Now().After(deadline) {
			break
		}
	}
	if !nv.File.Reported {
		return errors.New("server never reported its configuration file")
	}
	for k, v := range wantNode {
		switch {
		case !slices.Contains(nv.Override.Imported, k):
			problems = append(problems, "node key not imported: "+k)
		case !eqJSON(nv.Values[k], []byte(v)):
			problems = append(problems, fmt.Sprintf("node %s = %s, want %s", k, nv.Values[k], v))
		case nv.ValueSources[k] != apiv1.AgentSourceNode:
			problems = append(problems, fmt.Sprintf("node %s source %s", k, nv.ValueSources[k]))
		case !eqJSON(nv.File.Values[k], []byte(v)):
			problems = append(problems, fmt.Sprintf("node file report %s = %s", k, nv.File.Values[k]))
		}
	}
	// agent.scan_interval seeds the typed knob (card 42b), not values.
	if !slices.Contains(nv.Override.Imported, apiv1.NodeKeyScanIntervalMins) || nv.Override.ScanIntervalMinutes == nil || *nv.Override.ScanIntervalMinutes != 15 {
		problems = append(problems, fmt.Sprintf("scan interval not imported as 15 min: %v %v", nv.Override.Imported, nv.Override.ScanIntervalMinutes))
	}
	if len(nv.File.Shadowed) > 0 {
		problems = append(problems, fmt.Sprintf("node shadowed right after import: %v", nv.File.Shadowed))
	}
	if nv.State != apiv1.AgentApplied {
		problems = append(problems, fmt.Sprintf("node settings state %s %s", nv.State, nv.Error))
	}
	if !slices.Contains(nv.File.OriginCredentialNames, "media-ro") {
		problems = append(problems, fmt.Sprintf("edge file credentials %v", nv.File.OriginCredentialNames))
	}
	if len(problems) > 0 {
		return fmt.Errorf("node import:\n  %s", strings.Join(problems, "\n  "))
	}
	sort.Strings(nv.Override.Imported)
	ok("server settings: %d keys imported once (revision %d), values == file, applied, none shadowed: %s", len(nv.Override.Imported), nv.Override.Revision, strings.Join(nv.Override.Imported, ","))

	// Listen addresses (ST5): current == file == effective.
	var ls apiv1.ListenSettings
	c.mustCall("GET", "/api/v1/settings/listen", nil, 0, &ls)
	if ls.Current != ls.File || ls.Effective != ls.File || ls.File.Listen != "127.0.0.1:7400" || ls.File.NodeListen != ":7404" || ls.File.PublicURL != "http://127.0.0.1:7400" {
		return fmt.Errorf("listen: current %+v effective %+v file %+v", ls.Current, ls.Effective, ls.File)
	}
	ok("listen settings revision %d: current == effective == file (%s, %s, %s)", ls.Revision, ls.File.Listen, ls.File.NodeListen, ls.File.PublicURL)

	// Secrets stay in their files until imported by an operator: listed.
	var fc apiv1.FileCredentials
	c.mustCall("GET", "/api/v1/settings/file-credentials", nil, 0, &fc)
	have := map[string]bool{}
	for _, it := range fc.Items {
		have[it.Name] = true
	}
	for _, n := range []string{"ops-key", "aws-drill"} {
		if !have[n] {
			problems = append(problems, "file credential not listed: "+n)
		}
	}
	smtp := slices.ContainsFunc(fc.Items, func(it apiv1.FileCredential) bool { return slices.Contains(it.UsedBy, "smtp") })
	if !smtp {
		problems = append(problems, "smtp password file not listed")
	}
	var oc apiv1.OriginCredentialList
	c.mustCall("GET", "/api/v1/origin-credentials/stored", nil, 0, &oc)
	edgeFile := false
	for _, f := range oc.Files {
		b, _ := json.Marshal(f)
		edgeFile = edgeFile || bytes.Contains(b, []byte(`"media-ro"`))
	}
	if !edgeFile {
		problems = append(problems, "edge file credential media-ro not listed")
	}
	if len(problems) > 0 {
		return fmt.Errorf("credentials:\n  %s", strings.Join(problems, "\n  "))
	}
	ok("file credentials listed for import (%d: smtp, ssh key, aws) and edge file credential media-ro", len(fc.Items))

	// Effective behaviour unchanged: remote MCP is still on from the file.
	if err := mcpOn(); err != nil {
		return err
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil || !bytes.Equal(before, after) {
		return errors.New("configuration file changed by the import")
	}
	ok("remote MCP still served; configuration file untouched")
	return nil
}

func mcpOn() error {
	res, err := http.Get(base + "/.well-known/oauth-authorization-server")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !bytes.Contains(b, []byte(`"issuer"`)) {
		return fmt.Errorf("remote MCP metadata: %d %s", res.StatusCode, b)
	}
	return nil
}

// ---- shadow ----

func shadow() error {
	c, err := login()
	if err != nil {
		return err
	}
	var s apiv1.Settings
	c.mustCall("GET", "/api/v1/settings/cluster", nil, 0, &s)
	vals := map[string]json.RawMessage{}
	for k, v := range s.Current.Values {
		vals[k] = v
	}
	vals["smtp.timeout"] = json.RawMessage(`"50s"`)
	doc := apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: s.Current.Scope, Values: vals, Note: "settings drill",
		Reauth: &apiv1.CredentialReauth{Password: password}}
	c.mustCall("PUT", "/api/v1/settings/cluster", doc, s.Current.Revision, &s)
	var e *apiv1.SettingValue
	for i := range s.Effective {
		if s.Effective[i].Key == "smtp.timeout" {
			e = &s.Effective[i]
		}
	}
	if s.Current.Revision != 2 || e == nil || !e.FileShadowed || string(e.Value) != `"50s"` || !eqJSON(e.FileValue, []byte(`"45s"`)) {
		return fmt.Errorf("cluster shadow: revision %d %+v", s.Current.Revision, e)
	}
	ok("console change smtp.timeout 45s -> 50s: revision 2, file value 45s flagged shadowed")

	id, err := nodeID()
	if err != nil {
		return err
	}
	var nv apiv1.NodeAgentSettings
	c.mustCall("GET", "/api/v1/nodes/"+id+"/agent-settings", nil, 0, &nv)
	rec := nv.Override
	rec.Schema = apiv1.SchemaAgentSettings
	rec.Values = map[string]json.RawMessage{}
	for k, v := range nv.Override.Values {
		rec.Values[k] = v
	}
	rec.Values["log.level"] = json.RawMessage(`"error"`)
	rec.Note = "settings drill"
	rev := rec.Revision
	c.mustCall("PUT", "/api/v1/nodes/"+id+"/agent-settings", rec, rev, &nv)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(time.Second) {
		c.mustCall("GET", "/api/v1/nodes/"+id+"/agent-settings", nil, 0, &nv)
		if (slices.Contains(nv.File.Shadowed, "log.level") && nv.State == apiv1.AgentApplied) || time.Now().After(deadline) {
			break
		}
	}
	if !slices.Contains(nv.File.Shadowed, "log.level") || nv.State != apiv1.AgentApplied || !eqJSON(nv.Values["log.level"], []byte(`"error"`)) {
		return fmt.Errorf("node shadow: state %s shadowed %v log.level %s", nv.State, nv.File.Shadowed, nv.Values["log.level"])
	}
	ok("server change log.level warn -> error: applied, file value flagged shadowed %v", nv.File.Shadowed)
	return nil
}

// ---- downgrade: file values serve ----

func verifyFile() error {
	c, err := login()
	if err != nil {
		return err
	}
	id, err := nodeID()
	if err != nil {
		return err
	}
	var n apiv1.NodeIdentity
	c.mustCall("GET", "/api/v1/nodes/"+id, nil, 0, &n)
	if n.Membership != apiv1.MembershipApproved {
		return fmt.Errorf("server %s %s after downgrade", id, n.Membership)
	}
	if err := mcpOn(); err != nil {
		return fmt.Errorf("after downgrade: %w", err)
	}
	ok("release before runtime settings: owner login, server %s approved, remote MCP on from the file's mcp.enabled", id)
	return nil
}
