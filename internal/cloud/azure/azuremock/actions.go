package azuremock

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// record maps each ARM request the adapter sends to the Azure RBAC action
// it needs (and, for a deployment PUT, the actions of every templated
// resource) in Actions, so tests can compare them with the adapter's
// RequiredPermissions. Effective-permission reads need no action.
func (m *Server) record(method, lp string, body []byte) {
	var acts []string
	add := func(a ...string) { acts = append(acts, a...) }
	verb := map[string]string{http.MethodGet: "read", http.MethodPut: "write", http.MethodDelete: "delete"}[method]
	switch {
	case permRe.MatchString(lp) || opRe.MatchString(lp):
		// Own permissions: always allowed. Operation polls: not mocked at
		// their real paths (checked by name only).
	case lp == "/subscriptions" || subRe.MatchString(lp):
		add("Microsoft.Resources/subscriptions/read")
	case strings.HasSuffix(lp, "/locations") && strings.Count(lp, "/") == 3:
		add("Microsoft.Resources/subscriptions/locations/read")
	case rgRouteRe.MatchString(lp):
		add("Microsoft.Resources/subscriptions/resourceGroups/read")
	case strings.HasSuffix(lp, "/providers/microsoft.compute/skus"):
		add("Microsoft.Compute/skus/read")
	case offersRe.MatchString(lp):
		add("Microsoft.Compute/locations/publishers/artifacttypes/offers/read")
	case skuListRe.MatchString(lp):
		add("Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/read")
	case versionsRe.MatchString(lp):
		add("Microsoft.Compute/locations/publishers/artifacttypes/offers/skus/versions/read")
	case strings.HasSuffix(lp, "/providers/microsoft.compute/images") || imageGetRe.MatchString(lp):
		add("Microsoft.Compute/images/read")
	case galleryListRe.MatchString(lp):
		add("Microsoft.Compute/galleries/read")
	case galleryPathRe.MatchString(lp):
		g := galleryPathRe.FindStringSubmatch(lp)
		if g[2] == "" {
			add("Microsoft.Compute/galleries/images/read")
		} else {
			add("Microsoft.Compute/galleries/images/versions/read")
		}
	case agreementRe.MatchString(lp):
		add("Microsoft.MarketplaceOrdering/offerTypes/publishers/offers/plans/agreements/read")
	case strings.HasSuffix(lp, "/providers/microsoft.network/virtualnetworks") || vnetGetRe.MatchString(lp):
		add("Microsoft.Network/virtualNetworks/read")
	case depRe.MatchString(lp):
		g := depRe.FindStringSubmatch(lp)
		if g[3] != "" {
			add("Microsoft.Resources/deployments/cancel/action")
			break
		}
		add("Microsoft.Resources/deployments/" + verb)
		if method == http.MethodPut {
			add(templateActions(body)...)
		}
	case resRe.MatchString(lp):
		g := resRe.FindStringSubmatch(lp)
		typ := map[string]string{"virtualmachines": "Microsoft.Compute/virtualMachines", "networkinterfaces": "Microsoft.Network/networkInterfaces",
			"publicipaddresses": "Microsoft.Network/publicIPAddresses", "networksecuritygroups": "Microsoft.Network/networkSecurityGroups",
			"disks": "Microsoft.Compute/disks"}[g[2]]
		add(typ + "/" + verb)
	}
	if len(acts) == 0 {
		return
	}
	m.Mu.Lock()
	if m.Actions == nil {
		m.Actions = map[string]bool{}
	}
	for _, a := range acts {
		m.Actions[a] = true
	}
	m.Mu.Unlock()
}

var subnetRefRe = regexp.MustCompile(`/subnets/`)

// templateActions lists what deploying a template needs: writing each
// resource and joining what it references.
func templateActions(body []byte) []string {
	var b struct {
		Properties struct {
			Template struct {
				Resources []map[string]any `json:"resources"`
			} `json:"template"`
		} `json:"properties"`
	}
	if json.Unmarshal(body, &b) != nil {
		return nil
	}
	var out []string
	for _, r := range b.Properties.Template.Resources {
		typ, _ := r["type"].(string)
		out = append(out, typ+"/write")
		raw, _ := json.Marshal(r["properties"])
		s := string(raw)
		if subnetRefRe.MatchString(s) {
			out = append(out, "Microsoft.Network/virtualNetworks/subnets/join/action")
		}
		if strings.Contains(s, "/publicIPAddresses/") {
			out = append(out, "Microsoft.Network/publicIPAddresses/join/action")
		}
		if strings.Contains(s, "/networkSecurityGroups/") {
			out = append(out, "Microsoft.Network/networkSecurityGroups/join/action")
		}
		if strings.Contains(s, "/networkInterfaces/") {
			out = append(out, "Microsoft.Network/networkInterfaces/join/action")
		}
		if typ == "Microsoft.Compute/virtualMachines" {
			out = append(out, "Microsoft.Compute/disks/write") // the OS disk
		}
	}
	return out
}
