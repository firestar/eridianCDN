package config

import (
	"path/filepath"
	"testing"

	apiv1 "meridian/api/v1"
)

// Card 26: proxy origin settings on edges and the controller.
func TestOriginSettingsValidation(t *testing.T) {
	c := Example([]apiv1.Role{apiv1.RoleController, apiv1.RoleEdge})
	c.DataDir = t.TempDir()
	abs := filepath.Join(c.DataDir, "keys", "media.json")
	c.Controller.AllowOriginNetworks = []string{"10.0.0.0/8"}
	c.Edge.AllowOriginNetworks = []string{"10.20.0.0/16", "fd00::/8"}
	c.Edge.OriginCredentials = []OriginCredential{{Name: "media-ro", File: abs}}
	cust := apiv1.PrefixCustomer + "_" + "00000000000000000000000000"
	c.Controller.OriginCredentials = []CredentialOwners{{Name: "media-ro", Customers: []string{cust}}, {Name: "ops-root"}}
	c.Edge.CacheMaxBytes = MinCacheMaxBytes
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if reg := c.Controller.CredentialRegistry(); len(reg["media-ro"]) != 1 || reg["media-ro"][0] != cust {
		t.Fatalf("registry: %v", reg)
	}
	c.Controller.OriginCredentials = []CredentialOwners{{Name: "Bad"}, {Name: "a", Customers: []string{"svc_x"}}, {Name: "a"}}
	c.Controller.AllowOriginNetworks = []string{"10.0.0.0"}
	c.Edge.AllowOriginNetworks = []string{"not-a-cidr"}
	c.Edge.OriginCredentials = []OriginCredential{{Name: "Media", File: abs}, {Name: "x", File: "relative.json"},
		{Name: "x", File: abs}}
	c.Edge.CacheMaxBytes = 1024
	p := problems(t, c.Validate())
	for _, f := range []string{"controller.allow_origin_networks", "edge.allow_origin_networks", "edge.origin_credentials[0].name",
		"edge.origin_credentials[1].file", "edge.origin_credentials[2].name", "edge.cache_max_bytes",
		"controller.origin_credentials[0].name", "controller.origin_credentials[1].customers[0]", "controller.origin_credentials[2].name"} {
		if p[f] == "" {
			t.Errorf("no problem reported for %s (%v)", f, p)
		}
	}
}
