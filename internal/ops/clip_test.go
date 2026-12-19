package ops

import "testing"

func TestClip(t *testing.T) {
	if got := clip("a\r\nb\x7fc", 100); got != "a  b c" {
		t.Fatalf("clip = %q", got)
	}
	if got := clipBody("line one\nAction: drain\r\x00", 100); got != "line one\nAction: drain  " {
		t.Fatalf("clipBody = %q", got)
	}
	if got := clip("héllo", 2); got != "h" {
		t.Fatalf("clip on rune boundary = %q", got)
	}
}
