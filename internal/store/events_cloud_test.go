package store

import (
	"encoding/json"
	"strings"
	"testing"
)

// Console cloud credential fields (v25) never survive into event data.
func TestRedactCloudSecrets(t *testing.T) {
	in := `{"provider": "gcp", "ref": "aws-prod", "credential": {
		"aws": {"access_key_id": "AKIAFIXTUREKEYID0001", "secret_access_key": "aws-secret-fixture-value", "session_token": "sess-fixture-value"},
		"azure": {"tenant_id": "contoso.example", "client_id": "11111111-2222-3333-4444-555555555555", "client_secret": "azure-secret-fixture-value"},
		"gcp": {"service_account_key": "{\"type\":\"service_account\"}"}},
		"service_account_key": "gcp-key-fixture-value", "client_secret": "azure-secret-fixture-value-2"}`
	out, changed, err := Redact(json.RawMessage(in))
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	s := string(out)
	for _, secret := range []string{"aws-secret-fixture-value", "sess-fixture-value", "azure-secret-fixture-value", "gcp-key-fixture-value", "service_account\\\"", "AKIAFIXTUREKEYID0001"} {
		if strings.Contains(s, secret) {
			t.Errorf("secret %q survived: %s", secret, s)
		}
	}
	for _, keep := range []string{`"provider":"gcp"`, `"ref":"aws-prod"`} {
		if !strings.Contains(s, keep) {
			t.Errorf("non-secret %s lost: %s", keep, s)
		}
	}
}
