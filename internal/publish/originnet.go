package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
)

// errOriginForbidden: the origin resolved to an address outside the
// edge's origin restrictions.
var errOriginForbidden = errors.New("origin address not allowed")

// originTransport dials only allowed addresses (checked on the resolved
// address of every connection, so DNS cannot redirect an origin to
// loopback, private or metadata addresses), ignores proxy environment
// variables (a proxy would bypass the check) and never asks for
// compressed responses (cached bodies are what the origin stored).
func originTransport(allow []netip.Prefix) *http.Transport {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("%w: %s", errOriginForbidden, address)
			}
			if !apiv1.OriginAddrAllowed(ap.Addr(), allow) {
				return fmt.Errorf("%w: %s", errOriginForbidden, ap.Addr())
			}
			return nil
		}}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           256,
		MaxIdleConnsPerHost:    32,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

// credStore resolves credential_ref names to keys: stored credentials the
// controller pushed (card ST3; by ID, or by name for imported file
// credentials; memory only), else key files, re-reading a file when it
// changes (rotation needs no restart).
type credStore struct {
	files map[string]string
	mu    sync.Mutex
	cache map[string]cachedCred
	// stored are pushed credentials by ID and by name.
	stored, storedByName map[string]awsCredential
}

type cachedCred struct {
	mod  time.Time
	size int64
	cred awsCredential
}

// setStored replaces the pushed credentials.
func (c *credStore) setStored(byID, byName map[string]awsCredential) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stored, c.storedByName = byID, byName
}

func (c *credStore) get(name string) (awsCredential, error) {
	c.mu.Lock()
	if cr, ok := c.stored[name]; ok {
		c.mu.Unlock()
		return cr, nil
	}
	if cr, ok := c.storedByName[name]; ok {
		c.mu.Unlock()
		return cr, nil
	}
	c.mu.Unlock()
	if apiv1.IsStoredCredentialRef(name) {
		return awsCredential{}, fmt.Errorf("stored credential %s has not reached this edge yet", name)
	}
	file, ok := c.files[name]
	if !ok {
		return awsCredential{}, fmt.Errorf("credential_ref %q is not configured on this edge (edge.origin_credentials)", name)
	}
	fi, err := os.Stat(file)
	if err != nil {
		return awsCredential{}, fmt.Errorf("credential %q: %w", name, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cc, ok := c.cache[name]; ok && cc.mod.Equal(fi.ModTime()) && cc.size == fi.Size() {
		return cc.cred, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return awsCredential{}, fmt.Errorf("credential %q: %w", name, err)
	}
	var cr awsCredential
	if err := json.Unmarshal(b, &cr); err != nil || cr.AccessKeyID == "" || cr.SecretAccessKey == "" {
		// Never echo file content: it holds a secret.
		return awsCredential{}, fmt.Errorf("credential %q: file must be JSON with access_key_id and secret_access_key", name)
	}
	if c.cache == nil {
		c.cache = map[string]cachedCred{}
	}
	c.cache[name] = cachedCred{mod: fi.ModTime(), size: fi.Size(), cred: cr}
	return cr, nil
}
