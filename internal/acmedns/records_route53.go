package acmedns

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Route 53 record editing (contract 10.1/10.2): record sets map 1:1
// unless a routing policy (weighted, latency, failover, geolocation, ...)
// splits one name and type into several sets, or the set is an alias:
// both are read-only. A write is one change batch that DELETEs the set
// exactly as read and CREATEs the new one, so Route 53 refuses it when the
// set changed in between.

type r53Full struct {
	Name                    string   `xml:"Name"`
	Type                    string   `xml:"Type"`
	SetIdentifier           string   `xml:"SetIdentifier"`
	Weight                  string   `xml:"Weight"`
	Region                  string   `xml:"Region"`
	Failover                string   `xml:"Failover"`
	MultiValueAnswer        string   `xml:"MultiValueAnswer"`
	HealthCheckID           string   `xml:"HealthCheckId"`
	TrafficPolicyInstanceID string   `xml:"TrafficPolicyInstanceId"`
	TTL                     *int     `xml:"TTL"`
	Values                  []string `xml:"ResourceRecords>ResourceRecord>Value"`
	Alias                   *struct {
		HostedZoneID string `xml:"HostedZoneId"`
		DNSName      string `xml:"DNSName"`
	} `xml:"AliasTarget"`
	Other []struct {
		XMLName xml.Name
	} `xml:",any"`
	Inner string `xml:",innerxml"`
}

type r53List struct {
	Sets                 []r53Full `xml:"ResourceRecordSets>ResourceRecordSet"`
	IsTruncated          bool      `xml:"IsTruncated"`
	NextRecordName       string    `xml:"NextRecordName"`
	NextRecordType       string    `xml:"NextRecordType"`
	NextRecordIdentifier string    `xml:"NextRecordIdentifier"`
}

func (s r53Full) policy() string {
	var p []string
	add := func(on bool, name string) {
		if on {
			p = append(p, name)
		}
	}
	add(s.Weight != "", "weighted")
	add(s.Region != "", "latency")
	add(s.Failover != "", "failover")
	add(s.MultiValueAnswer != "", "multivalue answer")
	add(s.HealthCheckID != "", "health check")
	add(s.TrafficPolicyInstanceID != "", "traffic policy")
	for _, o := range s.Other {
		switch o.XMLName.Local {
		case "GeoLocation":
			p = append(p, "geolocation")
		case "GeoProximityLocation":
			p = append(p, "geoproximity")
		case "CidrRoutingConfig":
			p = append(p, "IP-based")
		}
	}
	return strings.Join(p, ", ")
}

// r53Group groups record sets by name and type.
func r53Group(sets []r53Full) []provSet {
	by := map[string][]r53Full{}
	var keys []string
	for _, s := range sets {
		k := strings.ToUpper(s.Type) + " " + unescapeName(s.Name, true)
		if _, ok := by[k]; !ok {
			keys = append(keys, k)
		}
		by[k] = append(by[k], s)
	}
	slices.Sort(keys)
	out := make([]provSet, 0, len(keys))
	for _, k := range keys {
		gs := by[k]
		typ, name, _ := strings.Cut(k, " ")
		ps := provSet{Name: name, Type: typ, native: gs}
		var fp []string
		var others []string
		for _, s := range gs {
			fp = append(fp, s.Inner)
			if s.TTL != nil && ps.TTL == 0 {
				ps.TTL = *s.TTL
			}
			ps.Values = append(ps.Values, presentationValues(typ, s.Values, true)...)
			if s.Alias != nil && ps.Alias == "" {
				ps.Alias = unescapeName(s.Alias.DNSName, true)
			}
			ps.Routing = ps.Routing || s.SetIdentifier != "" || s.policy() != ""
			for _, o := range s.Other {
				if n := o.XMLName.Local; !slices.Contains(others, n) && !slices.Contains([]string{"GeoLocation", "GeoProximityLocation", "CidrRoutingConfig"}, n) {
					others = append(others, n)
				}
			}
		}
		ps.fp = fingerprint("route53", fp)
		switch {
		case ps.Alias != "":
			ps.Values = []string{ps.Alias}
			ps.ReadOnly = fmt.Sprintf("a Route 53 alias to %s (hosted zone %s); Eridian has no equivalent, edit it in Route 53", ps.Alias, gs[0].Alias.HostedZoneID)
		case ps.Routing:
			pol := gs[0].policy()
			if pol == "" {
				pol = "routing"
			}
			ps.ReadOnly = fmt.Sprintf("Route 53 %s policy (%d record sets); edit it in Route 53", pol, len(gs))
		case len(others) > 0:
			ps.ReadOnly, ps.importable = "Route 53 options ("+strings.Join(others, ", ")+") are not shown here; edit the set in Route 53", true
		}
		ps.settle("Route 53")
		out = append(out, ps)
	}
	return out
}

func (r *route53) listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error) {
	q := url.Values{"maxitems": {strconv.Itoa(l.pageSize(300, 300))}}
	var all []r53Full
	for pages := 0; ; pages++ {
		if pages > l.max+1 {
			return nil, apiv1.NewError(apiv1.CodeResourceExhausted, "route53: too many pages")
		}
		var out r53List
		if err := r.do(ctx, http.MethodGet, "/hostedzone/"+z.ID+"/rrset", q, nil, &out); err != nil {
			return nil, err
		}
		if err := l.add(len(out.Sets)); err != nil {
			return nil, err
		}
		all = append(all, out.Sets...)
		if !out.IsTruncated || out.NextRecordName == "" {
			break
		}
		if q.Get("name") == out.NextRecordName && q.Get("type") == out.NextRecordType && q.Get("identifier") == out.NextRecordIdentifier {
			return nil, fmt.Errorf("route53: listing does not advance")
		}
		q.Set("name", out.NextRecordName)
		q.Set("type", out.NextRecordType)
		if out.NextRecordIdentifier != "" {
			q.Set("identifier", out.NextRecordIdentifier)
		} else {
			q.Del("identifier")
		}
	}
	return r53Group(all), nil
}

func (r *route53) readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error) {
	var out r53List
	if err := r.do(ctx, http.MethodGet, "/hostedzone/"+z.ID+"/rrset", url.Values{"name": {fqdn(name)}, "type": {typ}, "maxitems": {"100"}}, nil, &out); err != nil {
		return nil, err
	}
	var mine []r53Full
	for _, s := range out.Sets {
		if unescapeName(s.Name, true) == norm(name) && strings.EqualFold(s.Type, typ) {
			mine = append(mine, s)
		}
	}
	if len(mine) == 0 {
		return nil, nil
	}
	return &r53Group(mine)[0], nil
}

func (r *route53) ttlFor(ttl int, _ bool) (int, string) {
	if ttl == 0 {
		return apiv1.DefaultDomainTTL, fmt.Sprintf("Route 53 has no automatic TTL; %d seconds is used", apiv1.DefaultDomainTTL)
	}
	return ttl, ""
}

// r53Value is canonical value v as Route 53 takes it.
func r53Value(t apiv1.RecordType, v string) string {
	if t == apiv1.RecordTXT {
		return quoteChunks(v, true)
	}
	return dotted(t, v)
}

func (r *route53) writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error {
	var b strings.Builder
	if cur != nil {
		olds, _ := cur.native.([]r53Full)
		for _, s := range olds {
			b.WriteString("<Change><Action>DELETE</Action><ResourceRecordSet>" + s.Inner + "</ResourceRecordSet></Change>")
		}
	}
	if want != nil {
		t := apiv1.RecordType(want.Type)
		b.WriteString("<Change><Action>CREATE</Action><ResourceRecordSet><Name>" + xmlText(fqdn(want.Name)) + "</Name><Type>" + want.Type +
			"</Type><TTL>" + strconv.Itoa(want.TTL) + "</TTL><ResourceRecords>")
		for _, v := range want.Values {
			b.WriteString("<ResourceRecord><Value>" + xmlText(r53Value(t, v)) + "</Value></ResourceRecord>")
		}
		b.WriteString("</ResourceRecords></ResourceRecordSet></Change>")
	}
	if b.Len() == 0 {
		return nil
	}
	err := r.submit(ctx, z, "Eridian DNS editor", b.String())
	if err != nil && statusOf(err) == 400 {
		m := err.Error()
		if strings.Contains(m, "not match") || strings.Contains(m, "already exists") || strings.Contains(m, "not found") {
			return apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed in Route 53 since it was read: "+truncate(m, 300))
		}
	}
	return err
}
