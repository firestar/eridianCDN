package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// peerClient makes authenticated requests to share peers. Each peer gets
// its own transport whose TLS configuration accepts only that node's
// certificate; transports are replaced when the address, this node's
// certificate or the cluster's transport settings (card 36) change.
type peerClient struct {
	creds Credentials
	now   func() time.Time
	links *linkBook // optional: records directional link health (card 35)
	// rev, when set, carries the delivered link directions (card PD3):
	// reversed peers are reached over the connections they opened, peers
	// with no path are not dialed, re-addressed ones at their address.
	rev *Reverse

	mu  sync.Mutex
	tr  map[string]*peerTransport
	set apiv1.TransportSettings
}

type peerTransport struct {
	key string // address + own certificate serial + settings
	tr  *http.Transport
}

func newPeerClient(c Credentials, now func() time.Time) *peerClient {
	return &peerClient{creds: c, now: now, tr: map[string]*peerTransport{}, set: apiv1.DefaultTransportSettings()}
}

// configure switches to settings t (nil: built-in defaults). Transports
// built with other settings are rebuilt on their next use; idle ones close.
func (c *peerClient) configure(t *apiv1.TransportSettings) {
	next := apiv1.DefaultTransportSettings()
	if t != nil {
		next = *t
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set.SameValues(&next) {
		return
	}
	c.set = next
	for _, pt := range c.tr {
		pt.tr.CloseIdleConnections()
	}
}

func (c *peerClient) transport(p apiv1.SharePeer) (*http.Transport, error) {
	cert, _, _, ok := c.creds.PeerCredentials()
	if !ok {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "node has no certificate yet")
	}
	key := p.Address
	if cert.Leaf != nil {
		key += "|" + cert.Leaf.SerialNumber.String()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set := c.set
	key += fmt.Sprintf("|%d/%d/%d/%d", set.HandshakeTimeoutSeconds, set.ResponseTimeoutSeconds, set.IdleTimeoutSeconds, set.MaxIdlePerPeer)
	if pt := c.tr[p.NodeID]; pt != nil {
		if pt.key == key {
			return pt.tr, nil
		}
		pt.tr.CloseIdleConnections()
	}
	tr := &http.Transport{
		TLSClientConfig:       clientTLS(c.creds, p.NodeID, c.now),
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   time.Duration(set.HandshakeTimeoutSeconds) * time.Second,
		ResponseHeaderTimeout: time.Duration(set.ResponseTimeoutSeconds) * time.Second,
		IdleConnTimeout:       time.Duration(set.IdleTimeoutSeconds) * time.Second,
		MaxIdleConnsPerHost:   set.MaxIdlePerPeer,
	}
	c.tr[p.NodeID] = &peerTransport{key: key, tr: tr}
	return tr, nil
}

// forget drops transports of peers not in keep.
func (c *peerClient) forget(keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, pt := range c.tr {
		if !keep[id] {
			pt.tr.CloseIdleConnections()
			delete(c.tr, id)
		}
	}
}

// reset drops peer's transport (idle connections close), so the next
// request dials afresh (automation redial, card 37b).
func (c *peerClient) reset(peer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pt := c.tr[peer]; pt != nil {
		pt.tr.CloseIdleConnections()
		delete(c.tr, peer)
	}
}

func (c *peerClient) closeAll() { c.forget(nil) }

// route resolves how p is reached (card PD3): the transport, the URL host
// and an error when there is no path.
func (c *peerClient) route(p apiv1.SharePeer) (*http.Transport, string, error) {
	l := c.rev.Link(p.NodeID)
	switch l.PullMode() {
	case apiv1.LinkNone:
		return nil, "", apiv1.Errorf(apiv1.CodeUnavailable, "no network path to peer %s: %s", p.NodeID, l.Reason)
	case apiv1.LinkReverse:
		c.mu.Lock()
		set := c.set
		c.mu.Unlock()
		return c.rev.Transport(p.NodeID, set), ReverseHost(p.NodeID), nil
	}
	if l.Address != "" {
		p.Address = l.Address
	}
	if p.Address == "" {
		return nil, "", apiv1.Errorf(apiv1.CodeUnavailable, "peer %s has no peer listener address", p.NodeID)
	}
	tr, err := c.transport(p)
	return tr, p.Address, err
}

// reachable reports whether p can be fetched from at all (card PD3).
func (c *peerClient) reachable(p apiv1.SharePeer) bool {
	l := c.rev.Link(p.NodeID)
	switch l.PullMode() {
	case apiv1.LinkNone:
		return false
	case apiv1.LinkReverse:
		return true
	}
	return p.Address != "" || l.Address != ""
}

// get issues GET https://<peer>/peer/v1/shares/<share>/<op>?q. Non-2xx
// (except 304) responses become the peer's typed error.
func (c *peerClient) get(ctx context.Context, p apiv1.SharePeer, share, op string, q url.Values) (*http.Response, error) {
	tr, host, err := c.route(p)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "https", Host: host, Path: fmt.Sprintf("/peer/v1/shares/%s/%s", share, op), RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	start := time.Now() // monotonic: immune to clock steps
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.links.unreachable(p.NodeID, err)
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, fmt.Sprintf("peer %s unreachable", p.NodeID))
	}
	// The link worked unless the peer failed (5xx); 4xx are answers.
	c.links.answered(p.NodeID, time.Since(start), res.StatusCode >= 500, fmt.Sprintf("HTTP %d", res.StatusCode))
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotModified {
		return res, nil
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code.Known() {
		return nil, env.Error
	}
	return nil, apiv1.Errorf(apiv1.CodeUnavailable, "peer %s answered HTTP %d", p.NodeID, res.StatusCode)
}

// manifest fetches the manifest of one file version.
func (c *peerClient) manifest(ctx context.Context, p apiv1.SharePeer, share, path, hash string) (*apiv1.FileManifest, error) {
	res, err := c.get(ctx, p, share, "manifest", url.Values{"path": {path}, "hash": {hash}})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "read manifest")
	}
	var m apiv1.FileManifest
	if err := apiv1.Decode(data, apiv1.SchemaFileManifest, &m); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "peer sent an invalid manifest: "+err.Error())
	}
	if m.NodeID != p.NodeID || m.ShareID != share || m.Path != path || m.Hash != hash {
		return nil, apiv1.Errorf(apiv1.CodeUnavailable, "peer %s sent a manifest for another file", p.NodeID)
	}
	return &m, nil
}

// chunk opens chunk index of a file version; the caller verifies it.
func (c *peerClient) chunk(ctx context.Context, p apiv1.SharePeer, share, path, hash string, index int) (io.ReadCloser, error) {
	res, err := c.get(ctx, p, share, "chunk", url.Values{"path": {path}, "hash": {hash}, "index": {fmt.Sprint(index)}})
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}
