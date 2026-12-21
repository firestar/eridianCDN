package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Node side of card ST3: the configuration report sent with heartbeats,
// the live peer address, and the stored origin credential fetch/upload
// calls on the node listener.

// SetPeerAddress changes the peer address sent with the next heartbeat
// (node setting agent.advertise, applied live).
func (a *Agent) SetPeerAddress(addr string) {
	a.mu.Lock()
	changed := a.PeerAddress != addr
	a.PeerAddress = addr
	a.mu.Unlock()
	if changed {
		a.Nudge()
	}
}

// CurrentPeerAddress is the peer address the next heartbeat carries.
func (a *Agent) CurrentPeerAddress() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.PeerAddress
}

// nodeURL is the controller node listener URL of path (/node/v1/...).
func (a *Agent) nodeURL(path string) (string, error) {
	u, _, err := a.controllerURL()
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(u, "/node/v1/control") + path, nil
}

// post sends a JSON body to the node listener and decodes the answer
// into out (nil: none expected). Bodies may hold secrets: never logged.
func (a *Agent) post(ctx context.Context, path string, body, out any, want string) error {
	if _, ok := a.Identity.State(); !ok {
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "node is not enrolled")
	}
	u, err := a.nodeURL(path)
	if err != nil {
		return err
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "controller unreachable")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "read controller response")
	}
	if res.StatusCode >= 300 {
		var env apiv1.ErrorEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			return env.Error
		}
		return apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d", res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return apiv1.Decode(data, want, out)
}

// FetchOriginCredentials fetches the keys of stored origin credentials
// referenced by the applied snapshot.
func (a *Agent) FetchOriginCredentials(ctx context.Context, ids []string) (apiv1.OriginCredentialBundle, error) {
	var out apiv1.OriginCredentialBundle
	err := a.post(ctx, "/node/v1/origin-credentials", apiv1.OriginCredentialFetch{Schema: apiv1.SchemaOriginCredentialFetch, IDs: ids},
		&out, apiv1.SchemaOriginCredentialBundle)
	return out, err
}

// UploadOriginCredential uploads a file credential the snapshot asked for.
func (a *Agent) UploadOriginCredential(ctx context.Context, up apiv1.OriginCredentialUpload) error {
	up.Schema = apiv1.SchemaOriginCredentialUpload
	return a.post(ctx, "/node/v1/origin-credentials/upload", up, nil, "")
}
