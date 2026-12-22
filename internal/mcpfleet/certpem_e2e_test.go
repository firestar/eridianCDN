package mcpfleet_test

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestCertificatePEMHoldsNoKey: a private key pasted into certificate_pem
// is refused before the preview, and no answer repeats any of it.
func TestCertificatePEMHoldsNoKey(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	cert, key := selfSigned(t, "shop.example.com")
	body := strings.Split(key, "\n")[1]
	for name, pem := range map[string]string{
		"key after the chain":    cert + key,
		"key before the chain":   key + cert,
		"key alone":              key,
		"key named certificate":  strings.ReplaceAll(key, "PRIVATE KEY", "CERTIFICATE"),
		"broken key block":       cert + "-----BEGIN PRIVATE KEY-----\n" + body + "\n",
		"key without its header": body,
		"broken header":          cert + "-----BEGIN PRIVATE KEY----\n" + body + "\n",
	} {
		for _, secret := range []string{key, ""} {
			args := map[string]any{"action": "create", "fields": map[string]any{"name": "shop", "source": "imported", "certificate_pem": pem}}
			if secret != "" {
				args["private_key_pem"] = secret
			}
			res, raw := callRaw(t, cs, "eridian_certificate_change", args)
			if strings.Contains(raw, body) || strings.Contains(raw, "BEGIN") {
				t.Errorf("%s: the answer repeats the input: %s", name, raw)
			}
			if !res.IsError {
				t.Errorf("%s: previewed", name)
			} else if secret != "" {
				if e := callErr(t, cs, "eridian_certificate_change", args); e.Code != apiv1.CodeInvalidArgument || e.Field != "fields.certificate_pem" {
					t.Errorf("%s: %+v", name, e)
				}
			}
		}
	}
	// Comments between certificates stay allowed.
	args := map[string]any{"action": "create", "fields": map[string]any{"name": "shop", "source": "imported", "certificate_pem": "subject=shop\n" + cert},
		"private_key_pem": key}
	if res, raw := callRaw(t, cs, "eridian_certificate_change", args); res.IsError {
		t.Errorf("chain with a comment: %s", raw)
	}
}
