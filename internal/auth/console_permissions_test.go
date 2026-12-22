package auth

import (
	"os"
	"regexp"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// The console keeps its own copies of the permission lists (it offers them
// in the API credential form and on the MCP consent page before it has
// asked the controller anything). TestConsolePermissionLists fails when a
// copy differs from this package, so a permission added here cannot be
// missing from the console again (share_content.read was, in 1.1.13).

const (
	consoleCredentials = "../../web/src/accounts/credentials.ts"
	consoleTypes       = "../../web/src/api/types.ts"
	consoleLabels      = "../../web/src/accounts/model.ts"
	consoleAccess      = "../../web/src/access.ts"
)

var quoted = regexp.MustCompile(`"([a-z_]+\.[a-z_]+)"`)

// consoleList returns the quoted permission names in the part of file that
// block matches (its first group).
func consoleList(t *testing.T, file, block string) []string {
	t.Helper()
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(block).FindSubmatch(src)
	if m == nil {
		t.Fatalf("%s: no match for %s; update this test with the console", file, block)
	}
	var out []string
	for _, q := range quoted.FindAllSubmatch(m[1], -1) {
		out = append(out, string(q[1]))
	}
	return out
}

func TestConsolePermissionLists(t *testing.T) {
	names := func(ps []Permission) []string {
		out := make([]string, 0, len(ps))
		for _, p := range ps {
			out = append(out, string(p))
		}
		return out
	}
	all := names(AllPermissions)
	var operator, viewer []string
	for _, p := range AllPermissions {
		if rolePermissions[apiv1.UserOperator][p] {
			operator = append(operator, string(p))
		}
		if rolePermissions[apiv1.UserViewer][p] {
			viewer = append(viewer, string(p))
		}
	}
	for _, c := range []struct {
		what, file, block string
		want              []string
		anyOrder          bool
	}{
		{"permissions offered for API credentials and MCP clients (GRANTABLE)", consoleCredentials,
			`(?s)export const GRANTABLE = \[(.*?)\]`, GrantablePermissions(), false},
		{"permissions selected by default (DEFAULT_GRANTS)", consoleCredentials,
			`(?s)export const DEFAULT_GRANTS = \[(.*?)\]`, DefaultGrants(), false},
		{"the Permission type", consoleTypes, `(?s)export type Permission =(.*?);`, all, false},
		{"permission labels (permissionText keys)", consoleLabels,
			`(?s)export const permissionText: Record<Permission, string> = \{(.*?)\n\}`, all, true},
		{"the operator role's permissions", consoleAccess, `(?m)^  operator: \[(.*)\],$`, operator, false},
		{"the viewer role's permissions", consoleAccess, `(?m)^  viewer: \[(.*)\],$`, viewer, false},
	} {
		got := consoleList(t, c.file, c.block)
		want := c.want
		if c.anyOrder {
			got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s in %s differ from internal/auth:\n console %v\n server  %v", c.what, c.file, got, want)
		}
	}
	// A permission that is not a default must stay unselected in the form
	// whatever it is called: share_content.read ends in .read.
	if d := consoleList(t, consoleCredentials, `(?s)export const DEFAULT_GRANTS = \[(.*?)\]`); slices.Contains(d, string(PermShareContentRead)) ||
		slices.Contains(d, string(PermCredentialSecretWrite)) {
		t.Errorf("console default grants %v include a permission that is never a default", d)
	}
}
