package cloud

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Controller egress (card PD2). The controller is private and only dials
// out; new servers open SSH/WinRM and the node control listener only to
// the addresses its outbound connections come from: the setting
// cloud.egress_addresses, else what an outbound probe
// (cloud.egress_probe_url, a GET answering the caller's IP as text) saw.

// Egress probe cache.
const (
	egressTTL      = 15 * time.Minute
	egressRetry    = time.Minute
	egressTimeout  = 10 * time.Second
	egressMaxBytes = 256
)

type egressCache struct {
	mu       sync.Mutex
	url      string
	addr     string
	at       time.Time
	err      string
	fetching bool
}

func (s *Service) httpClient() *http.Client {
	if s.opts.HTTPClient != nil {
		return s.opts.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// probeURLOK accepts https probe URLs (and loopback http for fixtures).
func probeURLOK(u string) bool {
	return strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://127.0.0.1")
}

// probeEgress asks url for this controller's public address.
func (s *Service) probeEgress(ctx context.Context, url string) (string, error) {
	if !probeURLOK(url) {
		return "", fmt.Errorf("the egress probe URL must use https")
	}
	ctx, cancel := context.WithTimeout(ctx, egressTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("%s is unreachable from the controller", url)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered HTTP %d", url, resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, egressMaxBytes))
	a, err := netip.ParseAddr(strings.TrimSpace(string(b)))
	if err != nil {
		return "", fmt.Errorf("%s did not answer with an IP address", url)
	}
	return a.Unmap().String(), nil
}

// DetectEgress runs the probe now (bounded by its timeout) and returns
// the resulting egress.
func (s *Service) DetectEgress(ctx context.Context) apiv1.CloudEgress {
	url := s.conf().EgressProbeURL
	c := &s.egress
	if url != "" {
		addr, err := s.probeEgress(ctx, url)
		c.mu.Lock()
		c.url, c.at, c.fetching = url, s.now(), false
		if err != nil {
			c.err = err.Error()
		} else {
			c.addr, c.err = addr, ""
		}
		c.mu.Unlock()
		if err != nil {
			s.log.Warn("detect controller egress address", "url", url, "err", err)
		}
	}
	return s.Egress()
}

// Egress returns the egress addresses without waiting: the setting, else
// the cached probe result. A stale or missing probe result is refreshed
// in the background.
func (s *Service) Egress() apiv1.CloudEgress {
	cfg := s.conf()
	url := cfg.EgressProbeURL
	c := &s.egress
	c.mu.Lock()
	if c.url != url {
		c.addr, c.err, c.at = "", "", time.Time{}
	}
	wait := egressTTL
	if c.addr == "" {
		wait = egressRetry
	}
	if url != "" && !c.fetching && s.now().Sub(c.at) > wait {
		c.fetching = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*egressTimeout)
			defer cancel()
			s.DetectEgress(ctx)
		}()
	}
	e := apiv1.CloudEgress{Addresses: []string{}, ProbeURL: url, Detected: c.addr, Error: c.err}
	if !c.at.IsZero() && c.addr != "" {
		at := c.at.UTC().Truncate(time.Second)
		e.DetectedAt = &at
	}
	c.mu.Unlock()
	for _, a := range cfg.EgressAddresses {
		if p, err := apiv1.ParseEgressAddress(a); err == nil {
			e.Addresses = append(e.Addresses, p.String())
		}
	}
	switch {
	case len(e.Addresses) > 0:
		e.Source = apiv1.EgressSetting
	case e.Detected != "":
		p, _ := apiv1.ParseEgressAddress(e.Detected)
		e.Addresses, e.Source = []string{p.String()}, apiv1.EgressDetected
	default:
		e.Source = apiv1.EgressNone
	}
	return e
}

// egressSources returns the CIDRs the bootstrap and firewall open to,
// probing once when nothing is known yet; none is failed_precondition
// (reason no_egress).
func (s *Service) egressSources(ctx context.Context) ([]string, error) {
	e := s.Egress()
	if len(e.Addresses) == 0 && e.ProbeURL != "" {
		e = s.DetectEgress(ctx)
	}
	if len(e.Addresses) == 0 {
		why := "set cloud.egress_addresses or a working cloud.egress_probe_url"
		if e.Error != "" {
			why = e.Error + "; " + why
		}
		return nil, precondition("no_egress", "the controller's egress address is unknown (%s): new servers would not let it in", why)
	}
	return e.Addresses, nil
}
