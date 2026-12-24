package licenses

import (
	"os"
	"strings"
	"testing"
)

// TestOwnLicense: the embedded licence is the one in the repository's root.
func TestOwnLicense(t *testing.T) {
	root, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if string(root) != Own || !strings.Contains(Own, "GNU AFFERO GENERAL PUBLIC LICENSE\n                       Version 3") {
		t.Error("internal/licenses/LICENSE.txt is not the LICENSE of the repository")
	}
}
