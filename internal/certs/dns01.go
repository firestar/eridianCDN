package certs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// DNS-01 (card PD5): the controller never needs to be reached. It
// publishes _acme-challenge TXT records through a DNS provider's API,
// waits until the zone's nameservers answer them, lets the CA validate
// and removes them again. With a provider of kind eridian (card D4) the
// records go into a hosted domain as sets owned by acme and Present returns
// only once every assigned nameserver reports the new serial and answers
// the values over DNS; a nameserver that is off or offline fails the
// attempt with its name (backoff retries it), and the cleanup below and
// after a restart (storedDNS) removes the values from the hosted domain.

// dnsGroup is the values one provider publishes at one record name
// (example.com and *.example.com share _acme-challenge.example.com).
type dnsGroup struct {
	provider, domain string
	values           []string
}

func groupDNS(recs []challengeRecord) []dnsGroup {
	var out []dnsGroup
	idx := map[string]int{}
	for _, r := range recs {
		k := r.DNSProviderID + "|" + apiv1.ACMERecordName(r.Domain)
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, dnsGroup{provider: r.DNSProviderID, domain: r.Domain})
		}
		out[i].values = append(out[i].values, r.Value)
	}
	return out
}

// presentDNS records recs (for cleanup after a crash), then publishes
// them and waits for propagation. Records are appended to published
// before the provider is called, so the caller cleans up partial work.
func (s *Service) presentDNS(ctx context.Context, recs []challengeRecord, published *[]challengeRecord) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, r := range recs {
			if _, err := tx.Create(apiv1.ResourceACMEChallenge, r.Token, mustJSON(r), store.Change{Actor: issuerActor,
				Summary: "ACME DNS-01 record requested", EventData: mustJSON(map[string]any{"domain": r.Domain, "certificate_id": r.CertificateID,
					"dns_provider_id": r.DNSProviderID, "record": apiv1.ACMERecordName(r.Domain)})}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	*published = append(*published, recs...)
	dns := s.dns()
	for _, g := range groupDNS(recs) {
		if err := dns.Present(ctx, g.provider, g.domain, g.values); err != nil {
			return fmt.Errorf("dns-01 for %s: %w", g.domain, err)
		}
	}
	return nil
}

// storedDNS lists the DNS-01 records left in the store.
func (s *Service) storedDNS(ctx context.Context, st *store.Store) []challengeRecord {
	var out []challengeRecord
	_ = st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceACMEChallenge, func(res store.Resource) error {
			var c challengeRecord
			if json.Unmarshal(res.Data, &c) == nil && c.Type == apiv1.ChallengeDNS01 {
				out = append(out, c)
			}
			return nil
		})
	})
	return out
}

// cleanupDNS removes the TXT values of recs; failures are logged (the
// values are useless to anyone once the authorization ended).
func (s *Service) cleanupDNS(ctx context.Context, recs []challengeRecord) {
	dns := s.dns()
	if dns == nil || len(recs) == 0 {
		return
	}
	for _, g := range groupDNS(recs) {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := dns.CleanUp(cctx, g.provider, g.domain, g.values); err != nil {
			s.log.Warn("cannot remove ACME DNS-01 record; remove it from the zone by hand", "provider", g.provider,
				"record", apiv1.ACMERecordName(g.domain), "err", err)
		}
		cancel()
	}
}
