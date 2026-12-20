package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/aws/awsmock"
	"eridian/internal/cloud/azure/azuremock"
)

const testToken = "erdn1.fixture-invitation-token-0001"

func scripts(t *testing.T) (linux, windows string) {
	b := cloud.Bootstrap{CallbackURL: "https://127.0.0.1:7494", Token: testToken, NodeName: "use-edge-1",
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}}
	l, err := cloud.LinuxUserData(b)
	if err != nil {
		t.Fatal(err)
	}
	w, err := cloud.WindowsUserData(b)
	if err != nil {
		t.Fatal(err)
	}
	return l, w
}

// The fixture boots instances from the controller's real first-boot
// scripts.
func TestParseBootstrap(t *testing.T) {
	l, w := scripts(t)
	for _, c := range []struct {
		script, os string
	}{{l, "linux"}, {w, "windows"}} {
		b, ok := parseBootstrap(c.script)
		if !ok || b.URL != "https://127.0.0.1:7494" || b.Token != testToken || b.Name != "use-edge-1" || b.OS != c.os ||
			len(b.Roles) != 2 || b.Roles[1] != apiv1.RoleEdge {
			t.Fatalf("%s: %+v %v", c.os, b, ok)
		}
	}
	if _, ok := parseBootstrap("#!/bin/sh\necho hi\n"); ok {
		t.Fatal("parsed a script without a token")
	}
}

// Every logged call keeps the operation and parameters but never a
// bootstrap token, user data, password, key or fixture secret.
func TestRequestLogRedacts(t *testing.T) {
	l, _ := scripts(t)
	dir := t.TempDir()
	rl, err := openRequestLog(filepath.Join(dir, "requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	form := func(v url.Values) (string, string) { return v.Encode(), "application/x-www-form-urlencoded" }
	js := func(v any) (string, string) { b, _ := json.Marshal(v); return string(b), "application/json" }
	cases := []struct {
		provider, method, path string
		body                   func() (string, string)
		action                 string
	}{
		{"aws", "POST", "/ec2/us-east-1/", func() (string, string) {
			return form(url.Values{"Action": {"RunInstances"}, "UserData": {base64.StdEncoding.EncodeToString([]byte(l))},
				"NetworkInterface.1.SecurityGroupId.1": {"sg-01"}})
		}, "RunInstances"},
		{"azure", "POST", "/login/" + azuremock.Tenant + "/oauth2/v2.0/token", func() (string, string) {
			return form(url.Values{"client_secret": {azuremock.Secret}, "grant_type": {"client_credentials"}})
		}, "token"},
		{"azure", "PUT", "/arm/subscriptions/s/resourceGroups/rg/providers/Microsoft.Resources/deployments/d1", func() (string, string) {
			return js(map[string]any{"properties": map[string]any{
				"parameters": map[string]any{"customData": map[string]any{"value": l}, "adminPassword": map[string]any{"value": "P@ss-123"}},
				"template":   map[string]any{"resources": []any{map[string]any{"type": "Microsoft.Network/networkSecurityGroups", "name": "d1-nsg"}}}}})
		}, "PUT Microsoft.Resources/deployments"},
		{"gcp", "POST", "/oauth2/token", func() (string, string) {
			return form(url.Values{"assertion": {"eyJ.header.sig"}, "grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}})
		}, "token"},
		{"gcp", "POST", "/compute/projects/p/zones/us-central1-a/instances", func() (string, string) {
			return js(map[string]any{"name": "i1", "tags": map[string]any{"items": []string{"eridian-node"}},
				"metadata": map[string]any{"items": []any{map[string]any{"key": "startup-script", "value": l}}}})
		}, "instances.insert"},
		{"aws", "POST", "/ssm/us-east-1/", func() (string, string) { return js(map[string]any{"Names": []string{"/x"}}) }, "GetParameters"},
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201) })
	for _, c := range cases {
		body, ct := c.body()
		r, _ := http.NewRequestWithContext(context.Background(), c.method, "http://127.0.0.1"+c.path, strings.NewReader(body))
		r.Header.Set("Content-Type", ct)
		r.Header.Set("Authorization", "Bearer "+azuremock.AccessToken)
		if c.provider == "aws" && strings.HasPrefix(c.path, "/ssm/") {
			r.Header.Set("X-Amz-Target", "AmazonSSM.GetParameters")
		}
		rl.wrap(c.provider, ok).ServeHTTP(nopWriter{}, r)
	}
	rl.Close()
	data, err := os.ReadFile(rl.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"erdn1.", "ERIDIAN_TOKEN_EOF", azuremock.Secret, awsmock.Secret, "P@ss-123", "eyJ.header.sig", azuremock.AccessToken} {
		if strings.Contains(string(data), s) {
			t.Fatalf("log leaks %q:\n%s", s, data)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != len(cases) {
		t.Fatalf("%d lines", len(lines))
	}
	for i, line := range lines {
		var rec callRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Action != cases[i].action || rec.Status != 201 || rec.Seq != i+1 {
			t.Fatalf("line %d: %+v %v", i, rec, err)
		}
	}
	for _, want := range []string{`"NetworkInterface.1.SecurityGroupId.1":"sg-01"`, `"Microsoft.Network/networkSecurityGroups"`, `"eridian-node"`, `"key":"startup-script"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("log lost %s:\n%s", want, data)
		}
	}
}

type nopWriter struct{}

func (nopWriter) Header() http.Header         { return http.Header{} }
func (nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nopWriter) WriteHeader(int)             {}
