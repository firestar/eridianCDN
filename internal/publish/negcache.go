package publish

import (
	"net/http"

	apiv1 "eridian/api/v1"
)

// Negative caching (package C, contract section 8). Not built: nothing is
// kept.

const negativeCacheBuilt = false

// negKey is the key of a negative entry: the cache key with the request's
// host and scheme, which the origin sees. The zero key means off.
type negKey struct{ key, host, scheme string }

// negEntry is a kept answer.
type negEntry struct{}

// negKeyFor is r's negative key, or the zero key without cache.negative.
func (p *Proxy) negKeyFor(svc *apiv1.NodeService, key string, r *http.Request) negKey {
	if svc.Cache == nil || svc.Cache.Negative == nil {
		return negKey{}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return negKey{key: key, host: requestHost(r.Host), scheme: scheme}
}

// negativeGet returns the entry of key unless it expired or was purged.
func (p *Proxy) negativeGet(key negKey, svc *apiv1.NodeService) (negEntry, bool) {
	return negEntry{}, false
}

// negativePut keeps resp, an answer of ep other than 200, when the settings
// and the answer allow it. It may read resp.Body and must leave a body with
// the same bytes. It runs before requests waiting for the same fetch go on.
func (p *Proxy) negativePut(key negKey, svc *apiv1.NodeService, reqPath string, ep apiv1.OriginEndpoint, resp *http.Response) bool {
	return false
}

// negativeDrop forgets the entries of cache key after a 200 was stored.
func (p *Proxy) negativeDrop(cacheKey string) {}

// serveNegative answers r from the negative cache. Proxy.serve calls it when
// there is no normal entry, and again after another request's fetch.
func (p *Proxy) serveNegative(w http.ResponseWriter, r *http.Request, st *reqState, key negKey) bool {
	if key == (negKey{}) {
		return false
	}
	_, ok := p.negativeGet(key, &st.rt.svc)
	return ok
}

func previewNegativeCache(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
