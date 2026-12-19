package inventory

import "testing"

// Internal entries (staging, retained versions, state, markers) stay hidden
// whatever their case.
func TestIsInternalName(t *testing.T) {
	for name, want := range map[string]bool{
		PartialPrefix + "staging":  true,
		PartialPrefix + "versions": true,
		".eridian":                 true,
		".eridian-state":           true,
		".ERIDIAN-State":           true,
		".Eridian-partial-x":       true,
		"eridian.txt":              false,
		"notes.eridian":            false,
		".gitignore":               false,
		"":                         false,
	} {
		if got := IsInternalName(name); got != want {
			t.Errorf("IsInternalName(%q) = %v, want %v", name, got, want)
		}
	}
	for name, want := range map[string]bool{
		".eridian-partial-x": true,
		".eridian-state":     false,
		"partial":            false,
	} {
		if got := isPartialName(name); got != want {
			t.Errorf("isPartialName(%q) = %v, want %v", name, got, want)
		}
	}
}
