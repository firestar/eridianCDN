package v1

import (
	"strings"
	"testing"
)

func sampleFileManifest() *FileManifest {
	h := "sha256:" + strings.Repeat("ab", 32)
	return &FileManifest{Schema: SchemaFileManifest, NodeID: fixedID(PrefixNode, 1), ShareID: fixedID(PrefixShare, 4),
		Path: "assets/app.js", Size: MinChunkSize + 10, Hash: h, Mode: 0o644, ModTime: t0, ChunkSize: MinChunkSize,
		Chunks: []string{"sha256:" + strings.Repeat("01", 32), "sha256:" + strings.Repeat("02", 32)}}
}

func TestFileManifestGolden(t *testing.T) {
	checkGolden(t, "file_manifest.json", SchemaFileManifest, sampleFileManifest(), func() any { return &FileManifest{} })
}

func TestFileManifestValidate(t *testing.T) {
	bad := []func(m *FileManifest){
		func(m *FileManifest) { m.ChunkSize = 1 << 20 },
		func(m *FileManifest) { m.Chunks = m.Chunks[:1] },
		func(m *FileManifest) { m.Chunks[0] = "sha256:XYZ" },
		func(m *FileManifest) { m.Path = "../etc/passwd" },
		func(m *FileManifest) { m.Hash = "md5:00" },
		func(m *FileManifest) { m.Size = -1 },
		func(m *FileManifest) { m.Mode = 0o4755 },
	}
	for i, mut := range bad {
		m := sampleFileManifest()
		mut(m)
		if err := m.Validate(); err == nil {
			t.Errorf("case %d: invalid manifest accepted", i)
		}
	}
	empty := sampleFileManifest()
	empty.Size, empty.Chunks = 0, nil
	if err := empty.Validate(); err != nil {
		t.Errorf("empty file manifest: %v", err)
	}
}

func TestChunkSize(t *testing.T) {
	for _, c := range []struct{ size, want int64 }{
		{0, MinChunkSize}, {1, MinChunkSize}, {MinChunkSize * MaxManifestChunks, MinChunkSize},
		{MinChunkSize*MaxManifestChunks + 1, 2 * MinChunkSize}, {1 << 50, 1 << 36},
	} {
		if got := ChunkSize(c.size); got != c.want {
			t.Errorf("ChunkSize(%d) = %d, want %d", c.size, got, c.want)
		}
		if n := ChunkCount(c.size, ChunkSize(c.size)); n > MaxManifestChunks {
			t.Errorf("size %d: %d chunks", c.size, n)
		}
	}
}

func TestPeerAddress(t *testing.T) {
	for _, a := range []string{"10.0.0.7:7401", "[2001:db8::1]:7401", "node-7.example.internal:7401"} {
		if err := ValidatePeerAddress(a, false); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	if err := ValidatePeerAddress(":7401", true); err != nil {
		t.Errorf("bare port in heartbeat: %v", err)
	}
	for _, a := range []string{":7401", "0.0.0.0:7401", "host", "host:0", "host:99999", "bad_host!:1", "[::]:7401"} {
		if err := ValidatePeerAddress(a, false); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
}

func TestSnapshotPeers(t *testing.T) {
	self := fixedID(PrefixNode, 1)
	peers := []SharePeer{{NodeID: fixedID(PrefixNode, 2), Role: ShareReadWrite, Address: "10.0.0.2:7401"}, {NodeID: fixedID(PrefixNode, 3), Role: ShareReceiveOnly}}
	if err := validateSharePeers(peers, self); err != nil {
		t.Fatal(err)
	}
	for i, p := range [][]SharePeer{
		{{NodeID: self, Role: ShareReadWrite}},
		{peers[0], peers[0]},
		{{NodeID: fixedID(PrefixNode, 2), Role: "owner"}},
		{{NodeID: fixedID(PrefixNode, 2), Role: ShareSendOnly, Address: ":7401"}},
	} {
		if err := validateSharePeers(p, self); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
