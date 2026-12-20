package v1

import (
	"slices"
	"testing"
)

// v32: Azure server options are merged into the stored secret without
// touching the secret or identity fields.
func TestCloudAzureOptionsPatch(t *testing.T) {
	s := CloudAzureSecret{TenantID: "contoso.onmicrosoft.com", ClientID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", ClientSecret: "kept-secret",
		ResourceGroup: "rg", VMSizes: []string{"Standard_D2s_v5"}}
	o := s.AzureOptions()
	if o.DiskSKU != "Premium_LRS" || !o.PublicIP || len(o.Locations) != 0 || o.Locations == nil {
		t.Fatalf("defaults: %+v", o)
	}
	sizes := []string{" Standard_D2s_v5", "Standard_D4s_v5", "Standard_D4s_v5", ""}
	disk, pip, prem := "Standard_LRS", false, "Premium_LRS"
	p := CloudAzureOptionsPatch{VMSizes: &sizes, DiskSKU: &disk, PublicIP: &pip}
	changed := p.Apply(&s)
	if !slices.Equal(changed, []string{"vm_sizes", "disk_sku", "public_ip"}) || !slices.Equal(s.VMSizes, []string{"Standard_D2s_v5", "Standard_D4s_v5"}) ||
		s.DiskSKU != "Standard_LRS" || s.PublicIP == nil || *s.PublicIP || s.ClientSecret != "kept-secret" || s.Validate() != nil {
		t.Fatalf("apply: %v %+v", changed, s)
	}
	// Defaults are stored as empty; re-applying the same values changes nothing.
	on := true
	p2 := CloudAzureOptionsPatch{DiskSKU: &prem, PublicIP: &on}
	if ch := p2.Apply(&s); !slices.Equal(ch, []string{"disk_sku", "public_ip"}) || s.DiskSKU != "" || s.PublicIP != nil {
		t.Fatalf("defaults: %v %+v", ch, s)
	}
	if ch := p2.Apply(&s); len(ch) != 0 {
		t.Fatalf("no-op changed %v", ch)
	}
	empty := []string{}
	if ch := (&CloudAzureOptionsPatch{VMSizes: &empty}).Apply(&s); !slices.Equal(ch, []string{"vm_sizes"}) || s.VMSizes != nil {
		t.Fatalf("clear sizes: %v %+v", ch, s)
	}
	u := &CredentialOptionsUpdate{Schema: SchemaCredentialOptionsUpdate, Options: []byte(`[1]`)}
	if u.Validate() == nil {
		t.Fatal("non-object options accepted")
	}
}
