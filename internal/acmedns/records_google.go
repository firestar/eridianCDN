package acmedns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Google Cloud DNS record editing (contract 10.1/10.2): record sets map
// 1:1. Sets with a routing policy (geo, weighted round robin, failover)
// and fields the editor does not know are read-only. A write is one change
// that deletes the set exactly as read and adds the new one, so Cloud DNS
// refuses it when the set changed in between.

// gKnown are rrset fields the editor represents or that carry no data.
var gKnown = []string{"name", "type", "ttl", "rrdatas", "kind", "signatureRrdatas"}

func gSet(rs map[string]json.RawMessage) provSet {
	var name, typ string
	var ttl int
	var datas []string
	_ = json.Unmarshal(rs["name"], &name)
	_ = json.Unmarshal(rs["type"], &typ)
	_ = json.Unmarshal(rs["ttl"], &ttl)
	_ = json.Unmarshal(rs["rrdatas"], &datas)
	typ = strings.ToUpper(typ)
	ps := provSet{Name: unescapeName(name, false), Type: typ, TTL: ttl, Values: presentationValues(typ, datas, false), native: rs}
	raw, _ := json.Marshal(rs)
	ps.fp = fingerprint("google", string(raw))
	var unknown []string
	for k, v := range rs {
		if !slices.Contains(gKnown, k) && string(v) != "null" {
			unknown = append(unknown, k)
		}
	}
	slices.Sort(unknown)
	switch {
	case rs["routingPolicy"] != nil && string(rs["routingPolicy"]) != "null":
		ps.Routing = true
		kind := "routing"
		var rp map[string]json.RawMessage
		if json.Unmarshal(rs["routingPolicy"], &rp) == nil {
			for _, k := range []string{"geo", "wrr", "primaryBackup"} {
				if _, ok := rp[k]; ok {
					kind = map[string]string{"geo": "geolocation", "wrr": "weighted round robin", "primaryBackup": "failover"}[k]
				}
			}
		}
		ps.ReadOnly = "a Google Cloud DNS " + kind + " routing policy; edit it in Cloud DNS"
		if len(ps.Values) == 0 {
			ps.Values = []string{"(routing policy)"}
		}
	case len(unknown) > 0:
		ps.ReadOnly, ps.importable = "Cloud DNS fields ("+strings.Join(unknown, ", ")+") are not shown here; edit the set in Cloud DNS", true
	}
	ps.settle("Google Cloud DNS")
	return ps
}

func (g *googleDNS) rrsetsPath(z zoneRef) string {
	return "/managedZones/" + url.PathEscape(z.ID) + "/rrsets"
}

func (g *googleDNS) listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error) {
	q := url.Values{"maxResults": {strconv.Itoa(l.pageSize(500, 1000))}}
	var out []provSet
	for pages := 0; ; pages++ {
		if pages > l.max+1 {
			return nil, apiv1.NewError(apiv1.CodeResourceExhausted, "google cloud dns: too many pages")
		}
		var page struct {
			RRSets        []map[string]json.RawMessage `json:"rrsets"`
			NextPageToken string                       `json:"nextPageToken"`
		}
		if err := g.do(ctx, http.MethodGet, g.rrsetsPath(z)+"?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		if err := l.add(len(page.RRSets)); err != nil {
			return nil, err
		}
		for _, rs := range page.RRSets {
			out = append(out, gSet(rs))
		}
		if page.NextPageToken == "" {
			break
		}
		if page.NextPageToken == q.Get("pageToken") {
			return nil, fmt.Errorf("google cloud dns: listing does not advance")
		}
		q.Set("pageToken", page.NextPageToken)
	}
	return out, nil
}

func (g *googleDNS) readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error) {
	var page struct {
		RRSets []map[string]json.RawMessage `json:"rrsets"`
	}
	q := url.Values{"name": {fqdn(name)}, "type": {typ}}
	if err := g.do(ctx, http.MethodGet, g.rrsetsPath(z)+"?"+q.Encode(), nil, &page); err != nil {
		return nil, err
	}
	for _, rs := range page.RRSets {
		ps := gSet(rs)
		if ps.Name == norm(name) && ps.Type == typ {
			return &ps, nil
		}
	}
	return nil, nil
}

func (g *googleDNS) ttlFor(ttl int, _ bool) (int, string) {
	if ttl == 0 {
		return apiv1.DefaultDomainTTL, fmt.Sprintf("Cloud DNS has no automatic TTL; %d seconds is used", apiv1.DefaultDomainTTL)
	}
	return ttl, ""
}

func gValue(t apiv1.RecordType, v string) string {
	if t == apiv1.RecordTXT {
		return quoteChunks(v, false)
	}
	return dotted(t, v)
}

func (g *googleDNS) writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error {
	body := map[string]any{}
	if cur != nil {
		old, _ := cur.native.(map[string]json.RawMessage)
		body["deletions"] = []any{old}
	}
	if want != nil {
		t := apiv1.RecordType(want.Type)
		datas := make([]string, len(want.Values))
		for i, v := range want.Values {
			datas[i] = gValue(t, v)
		}
		body["additions"] = []any{map[string]any{"name": fqdn(want.Name), "type": want.Type, "ttl": want.TTL, "rrdatas": datas}}
	}
	err := g.do(ctx, http.MethodPost, "/managedZones/"+url.PathEscape(z.ID)+"/changes", body, nil)
	if st := statusOf(err); st == 412 || st == 409 {
		return apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed in Cloud DNS since it was read: "+truncate(err.Error(), 300))
	}
	return err
}
