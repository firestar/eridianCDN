package v1

import "testing"

// Card CS3: Azure console credentials — uppercase tenant domains, Azure
// location names (no hyphens) and the optional SSH public key.
func TestCloudAzureSecretValidate(t *testing.T) {
	ok := func() CloudAzureSecret {
		return CloudAzureSecret{TenantID: " Contoso.OnMicrosoft.COM ", ClientID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			ClientSecret: "secret-value-123", ResourceGroup: "eridian-nodes", Locations: []string{"westeurope", "eastus2"},
			SSHPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFvVXxSFnUjOXdvFB8I1pSW7Hy2Pr7dgUiEZFJ6aPgp ops@example"}
	}
	s := ok()
	if err := s.Validate(); err != nil || s.TenantID != "contoso.onmicrosoft.com" {
		t.Fatalf("valid: %v %q", err, s.TenantID)
	}
	for name, tc := range map[string]struct {
		mut   func(*CloudAzureSecret)
		field string
	}{
		"hyphenated location": {func(s *CloudAzureSecret) { s.Locations = []string{"west-europe"} }, "data.locations"},
		"ssh key not a key":   {func(s *CloudAzureSecret) { s.SSHPublicKey = "not a key" }, "data.ssh_public_key"},
		"ssh key two lines":   {func(s *CloudAzureSecret) { s.SSHPublicKey = "ssh-rsa AAAA\nssh-rsa BBBB" }, "data.ssh_public_key"},
		"tenant":              {func(s *CloudAzureSecret) { s.TenantID = "not a tenant" }, "data.tenant_id"},
		"vm size":             {func(s *CloudAzureSecret) { s.VMSizes = []string{"D2s_v5"} }, "data.vm_sizes"},
		"too many sizes":      {func(s *CloudAzureSecret) { s.VMSizes = make([]string, MaxAzureVMSizes+1) }, "data.vm_sizes"},
		"disk sku":            {func(s *CloudAzureSecret) { s.DiskSKU = "UltraSSD_LRS" }, "data.disk_sku"},
	} {
		s := ok()
		tc.mut(&s)
		err := s.Validate()
		if e, isErr := err.(*Error); !isErr || e.Field != tc.field {
			t.Fatalf("%s: %v", name, err)
		}
	}
	s = ok()
	s.SSHPublicKey = ""
	if err := s.Validate(); err != nil {
		t.Fatalf("no ssh key: %v", err)
	}
	// Optional catalog/provisioning options (CS3 gap): allow-list, disk, public IP.
	no := false
	for _, sku := range AzureDiskSKUs {
		s = ok()
		s.VMSizes, s.DiskSKU, s.PublicIP = []string{"Standard_D2s_v5", "Standard_B2s"}, sku, &no
		if err := s.Validate(); err != nil {
			t.Fatalf("options %s: %v", sku, err)
		}
	}
}
