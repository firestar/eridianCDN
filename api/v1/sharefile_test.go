package v1

import (
	"strings"
	"testing"
	"time"
)

func TestShareFileContract(t *testing.T) {
	for _, p := range []string{"a.txt", "site/index.html", "docs/eridian.txt", "x.eridian"} {
		if err := ValidateShareFilePath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "/a", "a/", "../a", "a/../b", ".eridian", ".Eridian-partial-x", "d/.eridian-cache/x", "a\\b", "nul", "a:b"} {
		if ValidateShareFilePath(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
	id, share := NewID(PrefixShareFileOp), NewID(PrefixShare)
	mt := time.Now()
	ok := []ShareFileOp{
		{ID: id, Kind: ShareFileOpUpload, ShareID: share, Path: "a", Size: 0},
		{ID: id, Kind: ShareFileOpUpload, ShareID: share, Path: "a", Size: MaxShareUploadBytes, NoReplace: true, ModTime: &mt},
		{ID: id, Kind: ShareFileOpDelete, ShareID: share, Path: "a"},
	}
	for _, o := range ok {
		if err := o.Validate(); err != nil {
			t.Errorf("%+v: %v", o, err)
		}
	}
	bad := []ShareFileOp{
		{ID: "x", Kind: ShareFileOpUpload, ShareID: share, Path: "a"},
		{ID: id, Kind: ShareFileOpUpload, ShareID: share, Path: "a", Size: MaxShareUploadBytes + 1},
		{ID: id, Kind: ShareFileOpUpload, ShareID: share, Path: "a", Size: -1},
		{ID: id, Kind: ShareFileOpDelete, ShareID: share, Path: "a", Size: 1},
		{ID: id, Kind: "move", ShareID: share, Path: "a"},
		{ID: id, Kind: ShareFileOpDelete, ShareID: share, Path: ".eridian-x"},
	}
	for _, o := range bad {
		if o.Validate() == nil {
			t.Errorf("%+v accepted", o)
		}
	}
	if err := validateShareFileOps(make([]ShareFileOp, MaxShareFileOps+1)); err == nil {
		t.Error("too many ops accepted")
	}
	res := ShareFileOpResult{Schema: SchemaShareFileOpResult, ID: id, Size: 3, SHA256: strings.Repeat("a", 64)}
	if err := res.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mod := range []func(*ShareFileOpResult){
		func(r *ShareFileOpResult) { r.Code = "nope" },
		func(r *ShareFileOpResult) { r.SHA256 = "ABC" },
		func(r *ShareFileOpResult) { r.Size = -1 },
		func(r *ShareFileOpResult) { r.ID = share },
	} {
		r := res
		mod(&r)
		if r.Validate() == nil {
			t.Errorf("%+v accepted", r)
		}
	}
	keys := KeyIndex(ClusterSettingKeys())
	k, found := keys[SettingShareUploadMaxBytes]
	if !found || *k.Max != MaxShareUploadBytes || string(k.Default) != "536870912" {
		t.Fatalf("setting %+v", k)
	}
}
