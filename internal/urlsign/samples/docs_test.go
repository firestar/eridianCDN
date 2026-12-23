package samples

import (
	"os"
	"strings"
	"testing"
)

// TestDocs: docs/signed-links.md shows the samples that TestSamples runs,
// letter by letter.
func TestDocs(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/signed-links.md")
	if err != nil {
		t.Fatal(err)
	}
	for file, lang := range map[string]string{"sign_url.py": "python", "sign_url.js": "js", "sign_url.go": "go"} {
		code, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(doc), "```"+lang+"\n"+strings.TrimSpace(string(code))+"\n```") {
			t.Errorf("docs/signed-links.md does not show %s as it is", file)
		}
	}
	for _, c := range calls {
		if c.sig != "" && !strings.Contains(string(doc), c.sig) {
			t.Errorf("docs/signed-links.md lacks the value for %s", c.Path)
		}
	}
}
