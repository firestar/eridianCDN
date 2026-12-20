package aws

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// ---- Price List Query API ----
//
// The Price List API has endpoints only in a few regions; Eridian calls it
// in us-east-1 (pricingRegion) whatever region it prices. A service
// control policy that denies us-east-1 therefore blocks pricing.

const (
	// hoursPerMonth converts hourly list prices (AWS bills 730 h/month).
	hoursPerMonth = 730
	// maxPricePages bounds one price query (100 products per page).
	maxPricePages = 200
)

type priceFilter struct {
	Type  string `json:"Type"`
	Field string `json:"Field"`
	Value string `json:"Value"`
}

type priceRequest struct {
	ServiceCode   string        `json:"ServiceCode"`
	Filters       []priceFilter `json:"Filters"`
	FormatVersion string        `json:"FormatVersion"`
	MaxResults    int           `json:"MaxResults,omitempty"`
	NextToken     string        `json:"NextToken,omitempty"`
}

type priceResponse struct {
	PriceList []string `json:"PriceList"`
	NextToken string   `json:"NextToken"`
}

// priceItem is one PriceList entry (a JSON document in a string).
type priceItem struct {
	Product struct {
		Attributes map[string]string `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]struct {
			PriceDimensions map[string]struct {
				Unit         string            `json:"unit"`
				PricePerUnit map[string]string `json:"pricePerUnit"`
			} `json:"priceDimensions"`
		} `json:"OnDemand"`
	} `json:"terms"`
}

// usdMicros converts a decimal USD amount times mult to micro-USD,
// rounding up (estimates never understate).
func usdMicros(dec string, mult int64) (int64, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(dec))
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt64(mult*1_000_000))
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// onDemandPrice returns the item's on-demand price in micro-USD per unit
// times mult, when it has exactly the unit wanted.
func (it priceItem) onDemandPrice(unit string, mult int64) (int64, bool) {
	for _, term := range it.Terms.OnDemand {
		for _, d := range term.PriceDimensions {
			if !strings.EqualFold(d.Unit, unit) {
				continue
			}
			if v, ok := usdMicros(d.PricePerUnit["USD"], mult); ok && v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}

// products pages through GetProducts.
func (p *Provider) products(ctx context.Context, k keys, filters []priceFilter, each func(priceItem)) error {
	next := ""
	for range maxPricePages {
		var res priceResponse
		err := p.c.jsonCall(ctx, k, "pricing", pricingRegion, "AWSPriceListService.GetProducts",
			priceRequest{ServiceCode: "AmazonEC2", Filters: filters, FormatVersion: "aws_v1", MaxResults: 100, NextToken: next}, &res)
		if err != nil {
			return err
		}
		for _, s := range res.PriceList {
			var it priceItem
			if json.Unmarshal([]byte(s), &it) == nil {
				each(it)
			}
		}
		if next = res.NextToken; next == "" {
			return nil
		}
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "aws pricing: more than %d pages of prices", maxPricePages)
}

func tm(field, value string) priceFilter {
	return priceFilter{Type: "TERM_MATCH", Field: field, Value: value}
}

// computeFilters select on-demand, shared-tenancy, used-capacity prices
// without preinstalled software for one OS (operation RunInstances is
// Linux/UNIX, RunInstances:0002 Windows with the license included).
func computeFilters(region, os string) []priceFilter {
	operatingSystem, operation := "Linux", "RunInstances"
	if os == "windows" {
		operatingSystem, operation = "Windows", "RunInstances:0002"
	}
	return []priceFilter{tm("regionCode", region), tm("productFamily", "Compute Instance"), tm("operatingSystem", operatingSystem),
		tm("operation", operation), tm("tenancy", "Shared"), tm("capacitystatus", "Used"), tm("preInstalledSw", "NA"),
		tm("marketoption", "OnDemand")}
}

// RegionPrices reads region's on-demand Linux and Windows prices for
// every instance type, keyed by catalog size ID, and the gp3 price
// (catalog v2; the engine loads it in the background and caches it).
func (p *Provider) RegionPrices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	_, k, err := parseCredential(cred)
	if err != nil {
		return cloud.RegionPrices{}, err
	}
	if !regionRe.MatchString(region) {
		return cloud.RegionPrices{}, invalid("region", "aws: %q is not a region", region)
	}
	out := cloud.RegionPrices{Sizes: map[string]int64{}}
	var mu sync.Mutex
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i, os := range []string{"linux", "windows"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.products(ctx, k, computeFilters(region, os), func(it priceItem) {
				t := it.Product.Attributes["instanceType"]
				if r := it.Product.Attributes["regionCode"]; r != "" && r != region {
					return
				}
				v, ok := it.onDemandPrice("Hrs", hoursPerMonth)
				if !ok || !instanceTypeRe.MatchString(t) {
					return
				}
				id := sizeRef{t, region, os}.id()
				mu.Lock()
				out.Sizes[id] = max(out.Sizes[id], v)
				mu.Unlock()
			})
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[2] = p.products(ctx, k, []priceFilter{tm("regionCode", region), tm("productFamily", "Storage"), tm("volumeApiName", "gp3")},
			func(it priceItem) {
				if v, ok := it.onDemandPrice("GB-Mo", 1); ok {
					mu.Lock()
					out.DiskPerGiB = max(out.DiskPerGiB, v)
					mu.Unlock()
				}
			})
	}()
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return cloud.RegionPrices{}, inRegion(region, "pricing:GetProducts", err)
		}
	}
	return out, nil
}

// cachedPrices are v1 catalog prices of one region.
type cachedPrices struct {
	p       cloud.RegionPrices
	expires time.Time
}

// v1Prices is RegionPrices cached for PriceTTL (the v1 catalog only).
func (p *Provider) v1Prices(ctx context.Context, cred cloud.Credential, region string) (cloud.RegionPrices, error) {
	key := credKey(cred) + "/" + region
	p.mu.Lock()
	if e, ok := p.prices[key]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.p, nil
	}
	p.mu.Unlock()
	pr, err := p.RegionPrices(ctx, cred, region)
	if err != nil {
		return pr, err
	}
	p.mu.Lock()
	p.prices[key] = cachedPrices{p: pr, expires: p.opts.Now().Add(p.opts.PriceTTL)}
	p.mu.Unlock()
	return pr, nil
}
