package config

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func cloudConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	c := Example([]apiv1.Role{apiv1.RoleController})
	c.DataDir = filepath.Join(dir, "data")
	c.Controller.NodeListen = "0.0.0.0:7404"
	c.Controller.Cloud = &Cloud{
		CallbackURL:   "https://ctl.example.internal:7404",
		EnrollTimeout: Duration(20 * time.Minute),
		Credentials: []CloudCredential{
			{Name: "aws-prod", Provider: apiv1.CloudAWS, File: filepath.Join(dir, "aws-prod.json")},
			{Name: "gcp-dev", Provider: apiv1.CloudGCP, File: filepath.Join(dir, "gcp-dev.json")},
		},
		Packages: []CloudPackage{
			{OS: "linux", Arch: "amd64", URL: "https://pkg.example.internal/meridian_1.0_amd64.deb", SHA256: strings.Repeat("ab", 32)},
			{OS: "linux", Arch: "amd64", URL: "https://pkg.example.internal/meridian-1.0.x86_64.rpm", SHA256: strings.Repeat("cd", 32)},
			{OS: "windows", Arch: "amd64", URL: "https://pkg.example.internal/meridian-1.0-x64.msi", SHA256: strings.Repeat("ef", 32)},
		},
	}
	return c
}

func TestCloudConfigValid(t *testing.T) {
	c := cloudConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	back, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	cr, ok := back.Controller.Cloud.Credential("gcp-dev")
	if !ok || cr.Provider != apiv1.CloudGCP {
		t.Fatalf("credential: %+v", cr)
	}
	if _, ok := back.Controller.Cloud.Credential("nope"); ok {
		t.Fatal("unknown credential found")
	}
	var none *Cloud
	if _, ok := none.Credential("aws-prod"); ok {
		t.Fatal("nil config has credentials")
	}
}

func TestCloudConfigProblems(t *testing.T) {
	cases := map[string]struct {
		mut   func(c *Cloud)
		field string
	}{
		"http callback":  {func(c *Cloud) { c.CallbackURL = "http://ctl.example:7404" }, "controller.cloud.callback_url"},
		"concurrency":    {func(c *Cloud) { c.Concurrency = 1000 }, "controller.cloud.concurrency"},
		"enroll timeout": {func(c *Cloud) { c.EnrollTimeout = Duration(time.Minute) }, "controller.cloud.enroll_timeout"},
		"bad name":       {func(c *Cloud) { c.Credentials[0].Name = "AWS Prod" }, "controller.cloud.credentials[0].name"},
		"duplicate":      {func(c *Cloud) { c.Credentials[1].Name = "aws-prod" }, "controller.cloud.credentials[1].name"},
		"provider":       {func(c *Cloud) { c.Credentials[0].Provider = "" }, "controller.cloud.credentials[0].provider"},
		"relative file":  {func(c *Cloud) { c.Credentials[0].File = "aws.json" }, "controller.cloud.credentials[0].file"},
		"missing file":   {func(c *Cloud) { c.Credentials[1].File = "" }, "controller.cloud.credentials[1].file"},
		"package os":     {func(c *Cloud) { c.Packages[0].OS = "darwin" }, "controller.cloud.packages[0].os"},
		"package arch":   {func(c *Cloud) { c.Packages[0].Arch = "386" }, "controller.cloud.packages[0].arch"},
		"package http":   {func(c *Cloud) { c.Packages[0].URL = "http://pkg.example.internal/m.deb" }, "controller.cloud.packages[0].url"},
		"package format": {func(c *Cloud) { c.Packages[2].URL = "https://pkg.example.internal/m.deb" }, "controller.cloud.packages[2].url"},
		"package sha256": {func(c *Cloud) { c.Packages[1].SHA256 = "ABC" }, "controller.cloud.packages[1].sha256"},
		"package dup":    {func(c *Cloud) { c.Packages[1].URL = "https://pkg.example.internal/other.deb" }, "controller.cloud.packages[1]"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := cloudConfig(t)
			tc.mut(c.Controller.Cloud)
			p := problems(t, c.Validate())
			if _, ok := p[tc.field]; !ok {
				t.Fatalf("want problem at %s, got %v", tc.field, p)
			}
		})
	}
}
