package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	apiv1 "eridian/api/v1"
)

// FetchGeoIP downloads the geolocation database sum (contract v44) from
// the controller's node listener into dst, resuming at offset bytes
// already held (HTTP Range). It writes at most limit bytes; callers
// verify the digest.
func (a *Agent) FetchGeoIP(ctx context.Context, sum string, offset, limit int64, dst io.Writer) (int64, error) {
	if _, ok := a.Identity.State(); !ok {
		return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "node is not enrolled")
	}
	if !apiv1.ValidSHA256Hex(sum) {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid geolocation database digest")
	}
	u, err := a.nodeURL("/node/v1/geoip/" + sum)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	res, err := (&http.Client{Transport: a.transport()}).Do(req)
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeUnavailable, err, "controller unreachable")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusOK && offset > 0:
		return 0, apiv1.NewError(apiv1.CodeConflict, "the controller ignored the range; restart the download")
	case res.StatusCode == http.StatusOK, res.StatusCode == http.StatusPartialContent:
	default:
		var env apiv1.ErrorEnvelope
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			return 0, env.Error
		}
		return 0, apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d", res.StatusCode)
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, max(limit-offset, 0)+1))
	if err != nil {
		return n, apiv1.Wrap(apiv1.CodeUnavailable, err, "read geolocation database")
	}
	if offset+n > limit {
		return n, apiv1.NewError(apiv1.CodeResourceExhausted, "the geolocation database is larger than announced")
	}
	return n, nil
}
