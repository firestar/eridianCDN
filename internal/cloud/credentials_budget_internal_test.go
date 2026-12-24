package cloud

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Contract v49: budget provider credentials go through the registry's
// secret types: validated, stored as the data object, never echoed.
func TestBudgetRenderSecret(t *testing.T) {
	tok := strings.Repeat("Ab1", 21) + "z"
	out, err := renderSecret(apiv1.CloudHetzner, json.RawMessage(`{"api_token":" `+tok+`"}`))
	if err != nil || string(out) != `{"api_token":"`+tok+`"}` {
		t.Fatalf("%s %v", out, err)
	}
	for in, field := range map[string]string{
		`{"api_token":"nope"}`:                           "data.api_token",
		`{"api_token":"` + tok + `","x":1}`:              "data",
		`{"api_token":"` + tok + `","regions":["fsn1"]}`: "data",
	} {
		_, err := renderSecret(apiv1.CloudHetzner, json.RawMessage(in))
		if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || errorField(err) != field || strings.Contains(err.Error(), tok) {
			t.Errorf("%s: %v", in, err)
		}
	}
	ovh := `{"user_name":"user-AbCdEf123456","password":"correct horse battery","project_id":"` + strings.Repeat("0f", 16) + `"}`
	out, err = renderSecret(apiv1.CloudOVH, json.RawMessage(ovh))
	if err != nil || strings.Contains(string(out), "auth_url") {
		t.Fatalf("ovh: %s %v", out, err)
	}
	evil := strings.TrimSuffix(ovh, "}") + `,"auth_url":"https://keystone.evil.example/v3"}`
	if _, err := renderSecret(apiv1.CloudOVH, json.RawMessage(evil)); errorField(err) != "data.auth_url" || strings.Contains(err.Error(), "correct horse") {
		t.Fatalf("foreign auth URL: %v", err)
	}
	// File import maps a token file back to the kind's data.
	if d, err := secretData(apiv1.CloudVultr, []byte(`{"api_token":"`+strings.Repeat("A1", 18)+`"}`)); err != nil || !strings.Contains(string(d), "api_token") {
		t.Fatalf("import: %s %v", d, err)
	}
	if _, err := secretData(apiv1.CloudVultr, []byte(`{"token":"x"}`)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("bad import: %v", err)
	}
	// Event data never keeps the new secret fields.
	red, changed, err := store.Redact(json.RawMessage(`{"data":{"api_token":"` + tok + `","password":"correct horse battery","user_name":"user-AbCdEf123456"}}`))
	if err != nil || !changed || strings.Contains(string(red), tok) || strings.Contains(string(red), "correct horse") || !strings.Contains(string(red), "user-AbCdEf123456") {
		t.Fatalf("redaction: %s %v", red, err)
	}
	// Budget providers have no legacy allow-lists.
	if r, s := legacyKeys(apiv1.CloudHetzner); r != "" || s != "" {
		t.Fatal(r, s)
	}
	if r, s := legacyKeys(apiv1.CloudAzure); r != "locations" || s != "vm_sizes" {
		t.Fatal(r, s)
	}
	if fixedHint(apiv1.CloudHetzner) == fixedHint("nope") || fixedHint(apiv1.CloudAWS) != "an Elastic IP associated with the instance" {
		t.Fatal("fixed address hints")
	}
}

// Linux first-boot data with a controller-made host key installs it as
// the only host key; a malformed key is refused.
func TestLinuxUserDataHostKey(t *testing.T) {
	sec, err := newBootSecret("hz-01")
	if err != nil {
		t.Fatal(err)
	}
	b, err := sec.bootstrap("hz-01", nil, []string{"198.51.100.7/32"}, true)
	if err != nil {
		t.Fatal(err)
	}
	ud, err := LinuxUserData(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<<'ERIDIAN_HOSTKEY_EOF'", "BEGIN OPENSSH PRIVATE KEY", "00-eridian-hostkey.conf", "rm -f \"$f\"", HostKeyFile} {
		if !strings.Contains(ud, want) {
			t.Errorf("user data lacks %q", want)
		}
	}
	if strings.Index(ud, "ERIDIAN_HOSTKEY_EOF") > strings.Index(ud, "authorized_keys") {
		t.Error("host key must be installed before the bootstrap user")
	}
	plain, _ := sec.bootstrap("hz-01", nil, []string{"198.51.100.7/32"}, false)
	if ud, _ := LinuxUserData(plain); strings.Contains(ud, "PRIVATE KEY") {
		t.Error("console-path user data carries a host key")
	}
	b.SSHHostKey = []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nERIDIAN_HOSTKEY_EOF\nrm -rf /\n-----END OPENSSH PRIVATE KEY-----")
	if _, err := LinuxUserData(b); err == nil {
		t.Fatal("heredoc breakout accepted")
	}
}
