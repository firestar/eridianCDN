package digitalocean

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The console guide (web/src/cloud/guides/digitalocean.ts) must list
// exactly the scopes the adapter needs, in the adapter's order. (Card B6
// adds the provider to permissions.json and guides.test.ts.)
func TestGuideScopes(t *testing.T) {
	b, err := os.ReadFile("../../../web/src/cloud/guides/digitalocean.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	block := func(start string) string {
		i := strings.Index(src, start)
		if i < 0 {
			t.Fatalf("%s not found in the guide", start)
		}
		j := strings.Index(src[i:], "];")
		return src[i : i+j]
	}
	quoted := regexp.MustCompile(`^\s*"([a-z_]+:[a-z_]+)",`)
	var scopes []string
	for _, line := range strings.Split(block("export const DIGITALOCEAN_SCOPES = ["), "\n") {
		if m := quoted.FindStringSubmatch(line); m != nil {
			scopes = append(scopes, m[1])
		}
	}
	if !slices.Equal(scopes, RequiredScopes()) {
		t.Fatalf("guide scopes %v != adapter %v", scopes, RequiredScopes())
	}
	var optional []string
	for _, m := range regexp.MustCompile(`permission: "([a-z_]+:[a-z_]+)"`).FindAllStringSubmatch(block("export const DIGITALOCEAN_OPTIONAL_SCOPES = ["), -1) {
		optional = append(optional, m[1])
	}
	if !slices.Equal(optional, OptionalScopes()) {
		t.Fatalf("guide optional scopes %v != adapter %v", optional, OptionalScopes())
	}
}
