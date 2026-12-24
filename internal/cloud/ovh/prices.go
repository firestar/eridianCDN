package ovh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Prices come from OVHcloud's public order catalog
// (GET https://<area API>/v1/order/catalog/public/cloud?ovhSubsidiary=<id>,
// no login; about 8 MB on 2026-12-24). It lists every Public Cloud plan of
// the subsidiary in its currency (locale.currencyCode), prices as integers
// in 1e-8 currency units (1000000000 = 10.00), without tax. Instances are
// addons of product "publiccloud-instance" with plan codes
// <flavor>.consumption (hourly, 1-AZ regions), <flavor>.consumption.3AZ
// (3-AZ regions), <flavor>.consumption.LZ.* (Local Zones) and
// <flavor>.monthly.postpaid (monthly commitments, never used). An hourly
// pricing is type "consumption" with capacity "consumption", commitment 0
// and either intervalUnit "hour" (interval 1) or intervalUnit "none" with
// the commercial price interval "PT1H" (the US catalog's form).
//
// The answer is streamed through a decoder that keeps only those hourly
// instance plans (catalogFilter, a transport under restapi), so the
// adapter never holds the whole catalog. The reduced list is cached per
// subsidiary for PriceTTL.

// planPrice is one hourly instance plan.
type planPrice struct {
	Hourly    int64  `json:"h,omitempty"` // 1e-8 currency units per hour
	Ambiguous bool   `json:"a,omitempty"` // several different hourly prices: unusable
	Windows   bool   `json:"w,omitempty"`
	GPUs      int    `json:"g,omitempty"`
	GPUModel  string `json:"m,omitempty"`
}

// priceList is the reduced catalog.
type priceList struct {
	Currency   string               `json:"currency"`
	Subsidiary string               `json:"subsidiary"`
	Plans      map[string]planPrice `json:"plans"`
}

type priceEntry struct {
	mu   sync.Mutex
	list *priceList
	at   time.Time
}

// CatalogPath is the price catalog path under the API root.
const CatalogPath = "/order/catalog/public/cloud"

// maxCatalog bounds the streamed catalog (8 MB in 2026).
const maxCatalog = 64 << 20

// priceListFor returns the reduced price list of a's subsidiary; nil with
// why when no subsidiary is known (prices unavailable, never guessed).
func (p *Provider) priceListFor(ctx context.Context, a *account) (*priceList, string, error) {
	sub, ok := a.sec.SubsidiaryOrDefault()
	if !ok {
		return nil, "no price: set the OVHcloud subsidiary of the account in the credential (prices depend on it)", nil
	}
	p.mu.Lock()
	e, ok := p.prices[sub.ID]
	if !ok {
		e = &priceEntry{}
		p.prices[sub.ID] = e
	}
	p.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.list != nil && p.opts.Now().Before(e.at.Add(p.opts.PriceTTL)) {
		return e.list, "", nil
	}
	pl, err := p.fetchPrices(ctx, sub)
	if err != nil {
		return nil, "", err
	}
	if pl.Subsidiary != "" && pl.Subsidiary != sub.ID {
		return nil, "", apiv1.NewError(apiv1.CodeUnavailable, "ovh: the price catalog answered for subsidiary "+pl.Subsidiary+", not "+sub.ID)
	}
	if !currencyRe.MatchString(pl.Currency) {
		return nil, "", apiv1.NewError(apiv1.CodeUnavailable, "ovh: the price catalog names no currency")
	}
	e.list, e.at = pl, p.opts.Now()
	p.log.Info("ovh: loaded the public price catalog", "subsidiary", sub.ID, "currency", pl.Currency, "hourly_plans", len(pl.Plans))
	return pl, "", nil
}

func (p *Provider) fetchPrices(ctx context.Context, sub apiv1.OVHSubsidiary) (*priceList, error) {
	o := p.restOptions(p.opts.PriceBaseURL(sub.PriceHost), nil)
	o.HTTPClient = &http.Client{Transport: catalogFilter{base: p.transport()}}
	c, err := restapi.New(o)
	if err != nil {
		return nil, cloud.Permanent(apiv1.Wrap(apiv1.CodeInternal, err, "ovh: price catalog client"))
	}
	var pl priceList
	if err := c.Do(ctx, http.MethodGet, CatalogPath, url.Values{"ovhSubsidiary": {sub.ID}}, nil, &pl); err != nil {
		if e, ok := restapi.AsError(err); ok {
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "ovh: public price catalog: "+e.Error())
		}
		return nil, err
	}
	return &pl, nil
}

// catalogFilter replaces a successful catalog answer by the reduced
// price list, decoding it as a stream.
type catalogFilter struct{ base http.RoundTripper }

func (f catalogFilter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := f.base.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	defer resp.Body.Close()
	pl, err := reduceCatalog(io.LimitReader(resp.Body, maxCatalog))
	if err != nil {
		return nil, fmt.Errorf("price catalog: %w", err)
	}
	b, err := json.Marshal(pl)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	resp.Header.Del("Content-Length")
	return resp, nil
}

// catalog addon fields read.
type cAddon struct {
	PlanCode string `json:"planCode"`
	Product  string `json:"product"`
	Pricings []struct {
		Type         string      `json:"type"`
		Capacities   []string    `json:"capacities"`
		Commitment   int         `json:"commitment"`
		Interval     int         `json:"interval"`
		IntervalUnit string      `json:"intervalUnit"`
		Price        json.Number `json:"price"`
		Mode         string      `json:"mode"`
	} `json:"pricings"`
	Blobs *struct {
		Commercial struct {
			Price struct {
				Interval string `json:"interval"`
			} `json:"price"`
		} `json:"commercial"`
		Technical struct {
			OS struct {
				Family string `json:"family"`
			} `json:"os"`
			GPU *struct {
				Number int    `json:"number"`
				Model  string `json:"model"`
			} `json:"gpu"`
		} `json:"technical"`
	} `json:"blobs"`
}

// reduceCatalog streams the catalog and keeps the hourly instance plans.
func reduceCatalog(r io.Reader) (*priceList, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	pl := &priceList{Plans: map[string]planPrice{}}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := t.(string)
		switch key {
		case "locale":
			var loc struct {
				CurrencyCode string `json:"currencyCode"`
				Subsidiary   string `json:"subsidiary"`
			}
			if err := dec.Decode(&loc); err != nil {
				return nil, err
			}
			pl.Currency, pl.Subsidiary = loc.CurrencyCode, loc.Subsidiary
		case "addons":
			if err := expectDelim(dec, '['); err != nil {
				return nil, err
			}
			for dec.More() {
				var a cAddon
				if err := dec.Decode(&a); err != nil {
					return nil, err
				}
				if a.Product == "publiccloud-instance" && strings.Contains(a.PlanCode, ".consumption") {
					if pp, ok := hourlyPlan(a); ok {
						pl.Plans[a.PlanCode] = pp
					}
				}
			}
			if _, err := dec.Token(); err != nil { // ]
				return nil, err
			}
		default:
			if err := skipValue(dec); err != nil {
				return nil, err
			}
		}
	}
	if pl.Currency == "" {
		return nil, errors.New("no locale.currencyCode")
	}
	return pl, nil
}

// hourlyPlan picks the addon's hourly price; false when it has none.
func hourlyPlan(a cAddon) (planPrice, bool) {
	pp := planPrice{}
	if a.Blobs != nil {
		pp.Windows = a.Blobs.Technical.OS.Family == "windows"
		if g := a.Blobs.Technical.GPU; g != nil && g.Number > 0 {
			pp.GPUs, pp.GPUModel = g.Number, g.Model
		}
	}
	hourlyBlob := a.Blobs != nil && a.Blobs.Commercial.Price.Interval == "PT1H"
	seen := map[int64]bool{}
	for _, pr := range a.Pricings {
		if pr.Type != "consumption" || pr.Commitment != 0 || (pr.Mode != "" && pr.Mode != "default") {
			continue
		}
		if !containsStr(pr.Capacities, "consumption") {
			continue
		}
		if !(pr.IntervalUnit == "hour" && pr.Interval == 1) && !(pr.IntervalUnit == "none" && hourlyBlob) {
			continue
		}
		v, err := strconv.ParseInt(pr.Price.String(), 10, 64)
		if err != nil || v < 0 || v > 1<<40 {
			pp.Ambiguous = true
			continue
		}
		seen[v] = true
	}
	switch len(seen) {
	case 0:
		if pp.Ambiguous {
			return pp, true
		}
		return planPrice{}, false
	case 1:
		for v := range seen {
			pp.Hourly = v
		}
		if pp.Hourly == 0 {
			pp.Ambiguous = true // a zero hourly price is never trusted
		}
		return pp, true
	}
	pp.Ambiguous = true
	return pp, true
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func expectDelim(dec *json.Decoder, d json.Delim) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if got, ok := t.(json.Delim); !ok || got != d {
		return fmt.Errorf("expected %q", d)
	}
	return nil
}

// skipValue reads and drops one JSON value token by token.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := t.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			default:
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
	}
}
