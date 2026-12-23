package urlsign

import (
	"net/url"
	"strings"
	"testing"
)

// TestFolderLinksStayInside: a link for a folder does not open a path that
// an origin server, or a proxy in front of it, may read as one outside.
func TestFolderLinksStayInside(t *testing.T) {
	key := testKey(t)
	l := Link{ServiceID: testService, Expires: testExpires, Prefix: true, Path: "/media/show/"}
	_, q, _ := strings.Cut(l.Target(key), "?")
	for _, seg := range []string{
		"..", ".", "%2e%2e", "..;", "..;x=1", "..;/a/..;", "..:x", "..%20", "%20..", "..%20.", "..%20;x", "...", "....", ".;x", "..%3Fa", "..%23a",
		"..%5C", "..%5Cx", "%5C..%5C", "..%09", "..%00", "..%00x", ".%09.", "..%7F",
		"%252e%252e", "%252E.", "..%252f", "..%252Fx", "..%255Cx", "..%253Bx", "..%2520", "..%2500", "%25252e%25252e", "x%252F..%252F..",
		"%C0%AE%C0%AE", "%E0%80%AE%E0%80%AE", "%25c0%25ae%25c0%25ae", "%25C0%25AE.", "..%25c0%25af", "%25u002e%25u002e", "%25u002E.",
		"%EF%BC%8E%EF%BC%8E", "%E2%80%A4%E2%80%A4", "%E2%80%A5", "..%EF%BC%8Fx", "..%EF%BC%BCx",
	} {
		check(t, seg, request("/media/show/"+seg+"/other/secret.txt?"+q), [][]byte{key}, Invalid)
		p, err := url.PathUnescape("/media/show/" + seg + "/")
		if err != nil {
			t.Fatal(err)
		}
		for _, folder := range []bool{false, true} {
			if CheckNewPath(p, folder) == nil {
				t.Errorf("a link for %q can be made", p)
			}
		}
	}
	for _, name := range []string{"a.b", "a..b", "..a", ".hidden", "a.", "v1..", "a;b", "a:b", "100%25", "%2541", "a%252e%252e", "%E2%80%A6", "a%20b", "..a;x", ";x", "%25zz", "_.", "1.2.3"} {
		check(t, name, request("/media/show/"+name+"/x?"+q), [][]byte{key}, OK)
	}
	if err := CheckNewPath("/media/..;/x", false); err == nil || !strings.Contains(err.Error(), "..;") {
		t.Errorf("no clear reason: %v", err)
	}
	// The work for a hostile path is bounded.
	HasDotSegment("/" + strings.Repeat("%25", MaxPathLen/3))
}
