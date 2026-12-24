package cloud_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/azure"
	"eridian/internal/cloud/digitalocean"
	"eridian/internal/cloud/gcp"
	"eridian/internal/cloud/hetzner"
	"eridian/internal/cloud/linode"
	"eridian/internal/cloud/ovh"
	"eridian/internal/cloud/vultr"
)

// The console's per-provider setup guides (web/src/cloud/guides) must list
// exactly the permissions the adapters check. This test keeps the shared
// fixture in step with the adapters; the web test (guides.test.ts) then
// checks every guide's list and copy blocks against the fixture.
//
//	go test ./internal/cloud -run TestGuidePermissionsFixture -args -update-guides

var updateGuides = flag.Bool("update-guides", false, "rewrite web/src/cloud/guides/permissions.json from the adapters")

const guideFixture = "../../web/src/cloud/guides/permissions.json"

type guidePermissions struct {
	Comment  string              `json:"_comment"`
	Provider map[string]provList `json:"providers"`
}

type provList struct {
	Permissions []string `json:"permissions"`
	// Optional are permissions only some features need (D5 gap 2: AWS
	// nameserver servers); the access check does not look for them and the
	// guide shows them as optional.
	Optional []string `json:"optional,omitempty"`
	Services []string `json:"services,omitempty"`
}

func TestGuidePermissionsFixture(t *testing.T) {
	want := guidePermissions{
		Comment: "Generated from the adapters' RequiredPermissions (go test ./internal/cloud -run TestGuidePermissionsFixture -args -update-guides). Do not edit by hand.",
		Provider: map[string]provList{
			"aws":   {Permissions: aws.RequiredPermissions(), Optional: aws.NameserverPermissions()},
			"azure": {Permissions: azure.RequiredPermissions()},
			"gcp":   {Permissions: gcp.RequiredPermissions(), Services: gcp.RequiredServices()},
			// Budget providers (contract v49): token scopes / ACLs / roles.
			"hetzner":      {Permissions: hetzner.RequiredPermissions()},
			"digitalocean": {Permissions: digitalocean.RequiredScopes(), Optional: digitalocean.OptionalScopes()},
			"vultr":        {Permissions: vultr.RequiredPermissions()},
			"linode":       {Permissions: linode.RequiredScopes()},
			"ovh":          {Permissions: ovh.RequiredPermissions()},
		},
	}
	b, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	path := filepath.FromSlash(guideFixture)
	if *updateGuides {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update-guides)", err)
	}
	if !bytes.Equal(got, b) {
		t.Fatalf("%s is out of date with the adapters' required permissions; run go test ./internal/cloud -run TestGuidePermissionsFixture -args -update-guides, then update the guides in web/src/cloud/guides", guideFixture)
	}
	for p, l := range want.Provider {
		seen := map[string]bool{}
		for _, x := range append(append([]string(nil), l.Permissions...), l.Optional...) {
			if seen[x] {
				t.Errorf("%s lists %s twice", p, x)
			}
			seen[x] = true
		}
	}
}
