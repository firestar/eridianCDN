package publish

import (
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

func manyKeys(from, n int) []apiv1.EdgeFeatures {
	var out []apiv1.EdgeFeatures
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	for i := from; i < from+n; i++ {
		k := []byte(apiv1.PrefixStoredCredential + "_" + strings.Repeat("0", 26))
		for j, x := len(k)-2, i; x > 0; j, x = j-1, x/32 {
			k[j] = alphabet[x%32]
		}
		out = append(out, apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: []string{string(k)}, MaxLifetimeSeconds: 60}})
	}
	return out
}

// TestSigningKeysPerEdge: a snapshot holds MaxNodeURLKeys key references;
// the write that would need more on one edge is refused.
func TestSigningKeysPerEdge(t *testing.T) {
	f := newEdgeFixture(t, 2, nil)
	keys := manyKeys(1, apiv1.MaxNodeURLKeys+1)
	domain := func(i int) string {
		return "d" + strings.Repeat("x", i%50) + "-" + string(rune('a'+i/50%26)) + string(rune('a'+i/1300)) + ".example.test"
	}
	for i, k := range keys[:apiv1.MaxNodeURLKeys] {
		r := proxyRequest("s", []string{domain(i)}, f.nodes[:1])
		sv := r.Service(strings.Replace(k.SignedURLs.KeyIDs[0], apiv1.PrefixStoredCredential, apiv1.PrefixService, 1), 1)
		sv.EdgeFeatures = k
		f.put(apiv1.ResourceService, sv.ID, sv)
	}
	for _, k := range []apiv1.EdgeFeatures{keys[0], keys[apiv1.MaxNodeURLKeys]} { // those written through the service below
		kid := k.SignedURLs.KeyIDs[0]
		f.put(apiv1.ResourceStoredCredential, kid, apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: kid, Kind: apiv1.CredentialKindURLSigning, Name: kid})
	}
	r := proxyRequest("one-more", []string{"more.example.test"}, f.nodes[:1])
	r.EdgeFeatures = keys[apiv1.MaxNodeURLKeys]
	_, err := f.pub.CreateService(f.ctx, f.owner, r)
	wantRefusal(t, err, "signed_urls.key_ids", "too_many_signing_keys")
	if err != nil && !strings.Contains(err.Error(), "2000") {
		t.Errorf("the limit is not named: %v", err)
	}
	if pv := f.preview(f.draft("", r)); pv.Valid || find(pv, "too_many_signing_keys") == nil {
		t.Errorf("preview %+v", pv.Problems)
	}
	other := r
	other.Targets.NodeIDs = f.nodes[1:]
	if _, err := f.pub.CreateService(f.ctx, f.owner, other); err != nil {
		t.Errorf("another edge: %v", err)
	}
	same := r
	same.Name, same.Domains, same.EdgeFeatures = "same-key", []string{"same.example.test"}, keys[0]
	if _, err := f.pub.CreateService(f.ctx, f.owner, same); err != nil {
		t.Errorf("a key the edge has already: %v", err)
	}
	if !slices.IsSortedFunc(keys, func(a, b apiv1.EdgeFeatures) int {
		return strings.Compare(a.SignedURLs.KeyIDs[0], b.SignedURLs.KeyIDs[0])
	}) {
		t.Error("test keys are not distinct")
	}
}
