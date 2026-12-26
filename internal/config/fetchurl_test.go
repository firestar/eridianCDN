package config

import (
	"strings"
	"testing"
)

// TestCloudPackagesLoopbackHTTP (B8 follow-up): cloud.packages and the
// signed release feed share CheckFetchURL, so http is accepted for
// loopback hosts only, for both; the settings validation path
// (ValidateControllerSettings) and the file path agree.
func TestCloudPackagesLoopbackHTTP(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://pkg.example.internal/e.deb":         true,
		"http://127.0.0.1:17480/1.4.0/e.deb":         true,
		"http://127.0.0.2/e.deb":                     true,
		"http://[::1]:17480/e.deb":                   true,
		"http://localhost:17480/e.deb":               true,
		"http://pkg.example.internal/e.deb":          false,
		"http://127.0.0.1.example.com/e.deb":         false,
		"http://10.0.0.5/e.deb":                      false,
		"https://user:pw@pkg.example.internal/e.deb": false,
		"ftp://127.0.0.1/e.deb":                      false,
	} {
		if err := CheckFetchURL(raw); (err == nil) != ok {
			t.Errorf("CheckFetchURL(%s) = %v, want ok=%v", raw, err, ok)
		}
		c := cloudConfig(t)
		c.Controller.Cloud.Packages[0].URL = raw
		bad := false
		for _, p := range ValidateControllerSettings(c.Controller) {
			if p.Field == "controller.cloud.packages[0].url" {
				bad = true
				if !ok && strings.Contains(raw, "http://") && !strings.Contains(p.Message, "https") && !strings.Contains(p.Message, "http(s)") {
					t.Errorf("%s: unclear message %q", raw, p.Message)
				}
			}
		}
		if bad == ok {
			t.Errorf("settings validation of %s: refused=%v, want ok=%v", raw, bad, ok)
		}
	}
}
