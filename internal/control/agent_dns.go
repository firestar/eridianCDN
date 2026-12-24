package control

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	apiv1 "eridian/api/v1"
)

// FetchDNSZone downloads hosted domain id's content with digest sum
// (contract v48 section 7.3, GET /node/v1/dns/zones/{id}/{sha256}) from the
// controller's node listener into dst. It writes at most limit bytes;
// callers check the digest and decode before answering from it. Works
// over node-dialed and controller-dialed connections alike (transport).
func (a *Agent) FetchDNSZone(ctx context.Context, id, sum string, limit int64, dst io.Writer) (int64, error) {
	if _, ok := a.Identity.State(); !ok {
		return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "node is not enrolled")
	}
	if apiv1.ValidateID(id, apiv1.PrefixDNSDomain) != nil {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid DNS domain id")
	}
	if !apiv1.ValidSHA256Hex(sum) {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid DNS content digest")
	}
	if limit <= 0 || limit > apiv1.MaxNameserverZoneSize {
		limit = apiv1.MaxNameserverZoneSize
	}
	u, err := a.nodeURL("/node/v1/dns/zones/" + url.PathEscape(id) + "/" + sum)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeUnavailable, err, "controller unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var env apiv1.ErrorEnvelope
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			return 0, env.Error
		}
		return 0, apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d", res.StatusCode)
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return n, apiv1.Wrap(apiv1.CodeUnavailable, err, "read DNS content")
	}
	if n > limit {
		return n, apiv1.NewError(apiv1.CodeResourceExhausted, "the DNS content is larger than announced")
	}
	return n, nil
}

// nameserverReport is Heartbeat.nameserver (nil without a nameserver).
// It runs while the heartbeat is built under a.mu: NameserverReport must
// never call back into the agent (nameserver.Node.Report does not).
func (a *Agent) nameserverReport() *apiv1.NameserverReport {
	if a.NameserverReport == nil {
		return nil
	}
	return a.NameserverReport()
}
