package acmedns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Azure DNS record editing (contract 10.1/10.2): record sets map 1:1.
// Alias record sets (targetResource) and properties the editor does not
// know are read-only. Writes replace only TTL and the records of the type
// and keep every other property (metadata); they carry the set's etag
// (If-Match, or If-None-Match: * to create), so Azure refuses them with
// 412 when the set changed in between.

type azRS struct {
	ID         string                     `json:"id"`
	Name       string                     `json:"name"`
	Type       string                     `json:"type"`
	Etag       string                     `json:"etag"`
	Properties map[string]json.RawMessage `json:"properties"`
}

// azField is the properties field of each record type.
var azField = map[string]string{"A": "ARecords", "AAAA": "AAAARecords", "CNAME": "CNAMERecord", "MX": "MXRecords", "NS": "NSRecords",
	"SRV": "SRVRecords", "TXT": "TXTRecords", "CAA": "CAARecords", "PTR": "PTRRecords", "SOA": "SOARecord", "DS": "DSRecords",
	"TLSA": "TLSARecords", "NAPTR": "NAPTRRecords"}

// azKnown are properties that carry no record data.
var azKnown = []string{"TTL", "fqdn", "provisioningState", "metadata", "targetResource", "trafficManagementProfile"}

func azType(t string) string {
	if i := strings.LastIndex(t, "/"); i >= 0 {
		t = t[i+1:]
	}
	return strings.ToUpper(t)
}

// values reads the records of rs (presentation form) and the properties
// the editor does not represent.
func (rs azRS) values(typ string) ([]string, []string) {
	var out, unknown []string
	field := azField[typ]
	for k, v := range rs.Properties {
		if k == field || slices.Contains(azKnown, k) || string(v) == "null" || string(v) == "[]" {
			continue
		}
		unknown = append(unknown, k)
	}
	slices.Sort(unknown)
	raw := rs.Properties[field]
	switch typ {
	case "A", "AAAA":
		var xs []struct {
			V4 string `json:"ipv4Address"`
			V6 string `json:"ipv6Address"`
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, x.V4+x.V6)
		}
	case "CNAME":
		var x struct {
			CNAME string `json:"cname"`
		}
		if json.Unmarshal(raw, &x) == nil && x.CNAME != "" {
			out = append(out, x.CNAME)
		}
	case "MX":
		var xs []struct {
			Preference int    `json:"preference"`
			Exchange   string `json:"exchange"`
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, fmt.Sprintf("%d %s", x.Preference, x.Exchange))
		}
	case "NS":
		var xs []struct {
			NS string `json:"nsdname"`
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, x.NS)
		}
	case "PTR":
		var xs []struct {
			PTR string `json:"ptrdname"`
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, x.PTR)
		}
	case "SRV":
		var xs []struct {
			Priority, Weight, Port int
			Target                 string
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, fmt.Sprintf("%d %d %d %s", x.Priority, x.Weight, x.Port, x.Target))
		}
	case "TXT":
		var xs []struct {
			Value []string `json:"value"`
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, strings.Join(x.Value, ""))
		}
	case "CAA":
		var xs []struct {
			Flags      int
			Tag, Value string
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, fmt.Sprintf("%d %s %q", x.Flags, x.Tag, x.Value))
		}
	case "SOA":
		var x struct {
			Host, Email                                      string
			SerialNumber, RefreshTime, RetryTime, ExpireTime int64
			MinimumTTL                                       int64
		}
		if json.Unmarshal(raw, &x) == nil {
			out = append(out, fmt.Sprintf("%s %s %d %d %d %d %d", x.Host, x.Email, x.SerialNumber, x.RefreshTime, x.RetryTime, x.ExpireTime, x.MinimumTTL))
		}
	default:
		if len(raw) > 0 {
			out = append(out, string(raw))
		}
	}
	return out, unknown
}

func (a *azureDNS) azSet(zone string, rs azRS) provSet {
	typ := azType(rs.Type)
	name := zone
	if rs.Name != "@" && rs.Name != "" {
		name = norm(rs.Name) + "." + zone
	}
	ps := provSet{Name: name, Type: typ, native: rs}
	if b, ok := rs.Properties["TTL"]; ok {
		_ = json.Unmarshal(b, &ps.TTL)
	}
	vals, unknown := rs.values(typ)
	ps.Values = vals
	props, _ := json.Marshal(rs.Properties)
	ps.fp = fingerprint("azure", rs.Etag, string(props))
	var target struct {
		ID string `json:"id"`
	}
	if b, ok := rs.Properties["targetResource"]; ok && json.Unmarshal(b, &target) == nil && target.ID != "" {
		ps.Alias = target.ID
		ps.ReadOnly = "an Azure alias record set (target resource " + target.ID + "); Eridian has no equivalent, edit it in Azure"
		if len(ps.Values) == 0 {
			ps.Values = []string{target.ID}
		}
	} else if b, ok := rs.Properties["trafficManagementProfile"]; ok && string(b) != "null" {
		ps.Routing = true
		ps.ReadOnly = "an Azure record set routed by a Traffic Manager profile; edit it in Azure"
	} else if len(unknown) > 0 {
		ps.ReadOnly, ps.importable = "Azure properties ("+strings.Join(unknown, ", ")+") are not shown here; edit the set in Azure", true
	}
	ps.settle("Azure DNS")
	return ps
}

// doFull sends a request to a full ARM URL (api-version included) with
// extra headers.
func (a *azureDNS) doFull(ctx context.Context, method, u string, extra http.Header, body any, out any) error {
	tok, err := a.token(ctx)
	if err != nil {
		return err
	}
	hdr := http.Header{"Authorization": {"Bearer " + tok}}
	for k, v := range extra {
		hdr[k] = v
	}
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
		hdr.Set("Content-Type", "application/json")
	}
	if _, err := a.env.call(ctx, method, u, hdr, b, out, azError); err != nil {
		return fmt.Errorf("azure dns: %w", err)
	}
	return nil
}

func (a *azureDNS) listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error) {
	u := a.zonePath(z.Name) + "/recordsets?api-version=" + azureAPIVersion + "&$top=" + strconv.Itoa(l.pageSize(100, 1000))
	var out []provSet
	for pages := 0; u != ""; pages++ {
		if pages > l.max+1 {
			return nil, apiv1.NewError(apiv1.CodeResourceExhausted, "azure dns: too many pages")
		}
		var page struct {
			Value    []azRS `json:"value"`
			NextLink string `json:"nextLink"`
		}
		if err := a.doFull(ctx, http.MethodGet, u, nil, nil, &page); err != nil {
			return nil, err
		}
		if err := l.add(len(page.Value)); err != nil {
			return nil, err
		}
		for _, rs := range page.Value {
			out = append(out, a.azSet(z.Name, rs))
		}
		u = page.NextLink
		// The bearer token goes to Azure Resource Manager only.
		if u != "" && !strings.HasPrefix(u, a.env.ep.AzureARM+"/") {
			return nil, fmt.Errorf("azure dns: the listing's next page is not on %s", a.env.ep.AzureARM)
		}
	}
	slices.SortFunc(out, func(x, y provSet) int { return strings.Compare(x.Type+" "+x.Name, y.Type+" "+y.Name) })
	return out, nil
}

func (a *azureDNS) readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error) {
	var rs azRS
	if err := a.do(ctx, http.MethodGet, a.typeURL(z, name, typ), nil, &rs); err != nil {
		if statusOf(err) == 404 {
			return nil, nil
		}
		return nil, err
	}
	if rs.Type == "" {
		rs.Type = typ
	}
	if rs.Name == "" {
		rs.Name = relName(name, z.Name)
	}
	ps := a.azSet(z.Name, rs)
	return &ps, nil
}

func (a *azureDNS) ttlFor(ttl int, _ bool) (int, string) {
	if ttl == 0 {
		return apiv1.DefaultDomainTTL, fmt.Sprintf("Azure DNS has no automatic TTL; %d seconds is used", apiv1.DefaultDomainTTL)
	}
	return ttl, ""
}

// azRecords is the properties value of canonical values vals of type t.
func azRecords(t apiv1.RecordType, vals []string) any {
	var out []any
	for _, v := range vals {
		d, err := apiv1.ParseRecordValue(t, v)
		if err != nil {
			continue
		}
		switch t {
		case apiv1.RecordA:
			out = append(out, map[string]string{"ipv4Address": d.Addr.String()})
		case apiv1.RecordAAAA:
			out = append(out, map[string]string{"ipv6Address": d.Addr.String()})
		case apiv1.RecordCNAME:
			return map[string]string{"cname": d.Target}
		case apiv1.RecordMX:
			out = append(out, map[string]any{"preference": d.Pref, "exchange": d.Target})
		case apiv1.RecordNS:
			out = append(out, map[string]string{"nsdname": d.Target})
		case apiv1.RecordSRV:
			out = append(out, map[string]any{"priority": d.Priority, "weight": d.Weight, "port": d.Port, "target": d.Target})
		case apiv1.RecordTXT:
			out = append(out, map[string]any{"value": apiv1.TXTChunks(d.Text)})
		case apiv1.RecordCAA:
			out = append(out, map[string]any{"flags": d.CAAFlags, "tag": d.CAATag, "value": d.CAAValue})
		}
	}
	return out
}

func (a *azureDNS) writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error {
	typ := ""
	name := ""
	var old azRS
	if cur != nil {
		old, _ = cur.native.(azRS)
		typ, name = cur.Type, cur.Name
	}
	if want != nil {
		typ, name = want.Type, want.Name
	}
	u := a.typeURL(z, name, typ) + "?api-version=" + azureAPIVersion
	hdr := http.Header{}
	if cur != nil && old.Etag != "" {
		hdr.Set("If-Match", old.Etag)
	}
	var err error
	if want == nil {
		if err = a.doFull(ctx, http.MethodDelete, u, hdr, nil, nil); err != nil && statusOf(err) == 404 {
			err = nil
		}
	} else {
		props := map[string]any{}
		for k, v := range old.Properties {
			if k != "fqdn" && k != "provisioningState" {
				props[k] = v
			}
		}
		props["TTL"] = want.TTL
		props[azField[typ]] = azRecords(apiv1.RecordType(typ), want.Values)
		if cur == nil {
			hdr.Set("If-None-Match", "*")
		}
		err = a.doFull(ctx, http.MethodPut, u, hdr, map[string]any{"properties": props}, nil)
	}
	if st := statusOf(err); st == 412 || st == 409 {
		return apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed in Azure DNS since it was read: "+truncate(err.Error(), 300))
	}
	return err
}
