package main

import (
	"encoding/json"
	"flag"
	"log"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
)

// Budget cloud fakes for the console (contract v49, card B6 browser
// checks). -budget hetzner,ovh registers fake.NewBudget providers under
// those IDs (locations fsn1 and nbg1, EUR prices with the disk included,
// one size without included traffic) and forces their registry Built flag
// on for this process only, so the controller offers them, their
// stored-credential kinds exist and the console can add accounts. Adapter
// cards replace these with their real adapters against mocks (B7).
//
// Console credentials: a token (or OVH password) containing "wrong" is
// rejected by the provider check; any other well-shaped one is accepted.
// Nothing leaves 127.0.0.1 and nothing costs money.
var budgetList = flag.String("budget", "", "budget providers to fake (comma list of hetzner,digitalocean,vultr,linode,ovh); forces their Built flag for this process")

const budgetSecret = "fixture-budget-secret-0001"

// budgetProviders returns the requested budget fakes; it must run before
// the controller services are built (credential kinds are registered then).
func budgetProviders(dir string) []cloud.Provider {
	if strings.TrimSpace(*budgetList) == "" {
		return nil
	}
	var out []cloud.Provider
	for _, id := range strings.Split(*budgetList, ",") {
		p := apiv1.CloudProvider(strings.TrimSpace(id))
		spec, ok := apiv1.CloudProviderSpecOf(p)
		if !ok || spec.CredentialKind == "" || spec.Test {
			log.Fatalf("-budget: %q is not a budget provider", id)
		}
		apiv1.OverrideCloudProviderBuilt(p, true)
		r := fake.NewBudget(budgetSecret, p)
		configure(r.Provider, p, r.Provider.Offer, dir)
		r.Provider.Accept = budgetCredential(p)
		out = append(out, r)
		log.Printf("budget fake: %s (%s)", spec.Label, p)
	}
	return out
}

// budgetCredential accepts the console's token or OVH user data
// (CloudTokenSecret / CloudOVHSecret); "wrong" in the secret is refused.
func budgetCredential(p apiv1.CloudProvider) func([]byte) (string, bool) {
	return func(data []byte) (string, bool) {
		var c struct {
			Token    string `json:"api_token"`
			Password string `json:"password"`
			Project  string `json:"project_id"`
		}
		if json.Unmarshal(data, &c) != nil {
			return "", false
		}
		secret, account := c.Token, "fixture-"+string(p)+"-project"
		if p == apiv1.CloudOVH {
			secret, account = c.Password, c.Project
		}
		if secret == "" || strings.Contains(strings.ToLower(secret), "wrong") {
			return account, false
		}
		return account, true
	}
}
