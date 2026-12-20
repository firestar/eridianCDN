package publish

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestProxyLiveSettings (card ST3): the cache bound, origin networks and
// stored credentials change without a restart; pushed credentials win
// over files of the same name and disappear when released.
func TestProxyLiveSettings(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "media.json")
	os.WriteFile(file, []byte(`{"access_key_id":"AKFILE","secret_access_key":"sf"}`), 0o600)
	p := &Proxy{Dir: filepath.Join(dir, "cache"), MaxBytes: 64 << 20, Credentials: map[string]string{"media-ro": file}}
	if err := p.init(); err != nil {
		t.Fatal(err)
	}
	// Fill the cache with two 10 MiB entries, then shrink to 16 MiB.
	for _, k := range []string{"svc_a-1", "svc_a-2"} {
		w, err := p.cache.begin()
		if err != nil {
			t.Fatal(err)
		}
		w.Write(make([]byte, 10<<20))
		if err := w.commit(cacheMeta{Key: k, ServiceID: "svc_a", Size: 10 << 20, StoredAt: time.Now(), FreshTill: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if n, b := p.CacheStats(); n != 2 || b != 20<<20 {
		t.Fatalf("before %d %d", n, b)
	}
	if err := p.SetCacheMax(apiv1.MinEdgeCacheBytes); err != nil {
		t.Fatal(err)
	}
	if _, b := p.CacheStats(); b > apiv1.MinEdgeCacheBytes || p.CacheMax() != apiv1.MinEdgeCacheBytes {
		t.Fatalf("not evicted: %d bytes, max %d", b, p.CacheMax())
	}
	if p.SetCacheMax(1024) == nil {
		t.Error("tiny cache accepted")
	}
	p.SetCacheMax(0)
	if p.CacheMax() != 64<<20 {
		t.Errorf("revert %d", p.CacheMax())
	}

	old := p.client.Load()
	p.SetAllow([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, true)
	if p.client.Load() == old {
		t.Error("origin client not rebuilt")
	}

	c, err := p.creds.get("media-ro")
	if err != nil || c.AccessKeyID != "AKFILE" {
		t.Fatalf("file %+v %v", c, err)
	}
	p.SetStoredCredentials([]apiv1.OriginCredentialMaterial{{ID: "scred_x", Name: "media-ro", Revision: 1,
		OriginKeys: apiv1.OriginKeys{AccessKeyID: "AKSTORED", SecretAccessKey: "ss"}}})
	if c, _ := p.creds.get("media-ro"); c.AccessKeyID != "AKSTORED" {
		t.Errorf("by name %+v", c)
	}
	if c, _ := p.creds.get("scred_x"); c.AccessKeyID != "AKSTORED" {
		t.Errorf("by id %+v", c)
	}
	p.SetStoredCredentials(nil)
	if c, _ := p.creds.get("media-ro"); c.AccessKeyID != "AKFILE" {
		t.Errorf("released %+v", c)
	}
	id := apiv1.NewID(apiv1.PrefixStoredCredential)
	if _, err := p.creds.get(id); err == nil {
		t.Error("unheld stored credential resolved")
	}
	if k, err := p.FileCredential("media-ro"); err != nil || k.AccessKeyID != "AKFILE" {
		t.Errorf("file credential %+v %v", k, err)
	}

	e := &Edge{HTTPSPort: 443, AltSvc: `h3=":443"; ma=86400`}
	e.SetPublicHTTPSPort(8443)
	if port, alt := e.publicPorts(); port != 8443 || alt != `h3=":8443"; ma=86400` {
		t.Errorf("ports %d %s", port, alt)
	}
	e.SetPublicHTTPSPort(0)
	if port, alt := e.publicPorts(); port != 443 || alt != e.AltSvc {
		t.Errorf("revert %d %s", port, alt)
	}
}
