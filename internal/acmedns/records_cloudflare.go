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

// Cloudflare record editing (contract 10.1/10.2): one record per value;
// TTL 1 is automatic (0 here); proxied per record. Records the editor
// keeps are patched in place, so their comments, tags and settings stay.

type cfRec struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Content    string          `json:"content"`
	TTL        int             `json:"ttl"`
	Proxied    *bool           `json:"proxied"`
	Priority   *int            `json:"priority"`
	Comment    *string         `json:"comment"`
	Tags       []string        `json:"tags"`
	Data       json.RawMessage `json:"data"`
	Settings   json.RawMessage `json:"settings"`
	ModifiedOn string          `json:"modified_on"`
}

// value is r's presentation value (MX and SRV priority, SRV and CAA data).
func (r cfRec) value() string {
	prio := 0
	if r.Priority != nil {
		prio = *r.Priority
	}
	switch strings.ToUpper(r.Type) {
	case "MX":
		return fmt.Sprintf("%d %s", prio, r.Content)
	case "SRV":
		var d struct {
			Priority, Weight, Port int
			Target                 string
		}
		if json.Unmarshal(r.Data, &d) == nil && d.Target != "" {
			return fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, d.Target)
		}
		return fmt.Sprintf("%d %s", prio, r.Content)
	case "CAA":
		var d struct {
			Flags      int
			Tag, Value string
		}
		if json.Unmarshal(r.Data, &d) == nil && d.Tag != "" {
			return fmt.Sprintf("%d %s %q", d.Flags, d.Tag, d.Value)
		}
	case "TXT":
		if s, ok := parseQuoted(r.Content, false); ok {
			return s
		}
	}
	return r.Content
}

// cfSettingsOn lists the record settings that are on (flatten_cname,
// ipv4_only, ...): the editor does not show them.
func cfSettingsOn(raw json.RawMessage) []string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var on []string
	for k, v := range m {
		if b, ok := v.(bool); ok && b {
			on = append(on, k)
		}
	}
	slices.Sort(on)
	return on
}

// cfGroup groups records into sets.
func cfGroup(zone string, recs []cfRec) []provSet {
	by := map[string][]cfRec{}
	var keys []string
	for _, r := range recs {
		k := strings.ToUpper(r.Type) + " " + norm(r.Name)
		if _, ok := by[k]; !ok {
			keys = append(keys, k)
		}
		by[k] = append(by[k], r)
	}
	slices.Sort(keys)
	out := make([]provSet, 0, len(keys))
	for _, k := range keys {
		rs := by[k]
		slices.SortFunc(rs, func(a, b cfRec) int { return strings.Compare(a.ID, b.ID) })
		typ, name, _ := strings.Cut(k, " ")
		ps := provSet{Name: name, Type: typ, native: rs}
		ttl := func(r cfRec) int {
			if r.TTL == 1 {
				return 0
			}
			return r.TTL
		}
		ps.TTL = ttl(rs[0])
		px := func(r cfRec) bool { return r.Proxied != nil && *r.Proxied }
		if proxiable(apiv1.RecordType(typ)) {
			p := px(rs[0])
			ps.Proxied = &p
		}
		mixed := false
		var fp []any
		var settings []string
		for _, r := range rs {
			ps.Values = append(ps.Values, r.value())
			mixed = mixed || ttl(r) != ps.TTL || px(r) != px(rs[0])
			ps.proxiedAny = ps.proxiedAny || px(r)
			comment := ""
			if r.Comment != nil {
				comment = *r.Comment
			}
			fp = append(fp, []any{r.ID, r.Content, r.TTL, px(r), r.Priority, string(r.Data), comment, r.Tags, string(r.Settings), r.ModifiedOn})
			for _, s := range cfSettingsOn(r.Settings) {
				if !slices.Contains(settings, s) {
					settings = append(settings, s)
				}
			}
		}
		ps.fp = fingerprint("cloudflare", fp)
		switch {
		case typ == "CNAME" && name == zone:
			ps.ReadOnly, ps.importable = "a CNAME at the apex is flattened by Cloudflare; edit it at Cloudflare", true
		case mixed:
			ps.ReadOnly, ps.importable = "the records of this set differ in TTL or proxied; make them equal at Cloudflare to edit the set here", true
		case len(settings) > 0:
			ps.ReadOnly, ps.importable = "Cloudflare record settings ("+strings.Join(settings, ", ")+") are not shown here; edit the set at Cloudflare", true
		}
		ps.settle("Cloudflare")
		out = append(out, ps)
	}
	return out
}

func (c *cloudflare) recordsPath(z zoneRef) string {
	return "/zones/" + url.PathEscape(z.ID) + "/dns_records"
}

// pages reads every page of a dns_records query.
func (c *cloudflare) pages(ctx context.Context, z zoneRef, q url.Values, per int, l *lister) ([]cfRec, error) {
	var all []cfRec
	limit := MaxProviderRecords/max(per, 1) + 2
	if l != nil {
		limit = l.max/max(per, 1) + 2
	}
	for page := 1; page <= limit; page++ {
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(per))
		var rs []cfRec
		env, err := c.doEnv(ctx, http.MethodGet, c.recordsPath(z)+"?"+q.Encode(), nil, &rs)
		if err != nil {
			return nil, err
		}
		if l != nil {
			if err := l.add(len(rs)); err != nil {
				return nil, err
			}
		}
		all = append(all, rs...)
		if len(rs) == 0 || env.ResultInfo == nil || page >= env.ResultInfo.TotalPages {
			return all, nil
		}
	}
	return nil, apiv1.NewError(apiv1.CodeResourceExhausted, "cloudflare: too many pages")
}

func (c *cloudflare) listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error) {
	rs, err := c.pages(ctx, z, url.Values{}, l.pageSize(100, 5000), l)
	if err != nil {
		return nil, err
	}
	return cfGroup(z.Name, rs), nil
}

func (c *cloudflare) readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error) {
	rs, err := c.pages(ctx, z, url.Values{"type": {typ}, "name": {norm(name)}}, 100, nil)
	if err != nil {
		return nil, err
	}
	var mine []cfRec
	for _, r := range rs {
		if strings.EqualFold(r.Type, typ) && norm(r.Name) == norm(name) {
			mine = append(mine, r)
		}
	}
	if len(mine) == 0 {
		return nil, nil
	}
	return &cfGroup(z.Name, mine)[0], nil
}

func (c *cloudflare) ttlFor(ttl int, proxied bool) (int, string) {
	switch {
	case proxied && ttl != 0:
		return 0, "proxied records use Cloudflare's automatic TTL"
	case proxied, ttl == 0:
		return 0, ""
	case ttl < 60:
		return 60, "Cloudflare's lowest TTL is 60 seconds (or automatic); 60 is used"
	}
	return ttl, ""
}

// cfBody is the record body of canonical value v in set want.
func cfBody(want *provSet, v string) map[string]any {
	ttl := want.TTL
	if ttl == 0 {
		ttl = 1
	}
	m := map[string]any{"type": want.Type, "name": want.Name, "ttl": ttl}
	t := apiv1.RecordType(want.Type)
	if proxiable(t) && want.Proxied != nil {
		m["proxied"] = *want.Proxied
	}
	d, err := apiv1.ParseRecordValue(t, v)
	if err != nil {
		m["content"] = v
		return m
	}
	switch t {
	case apiv1.RecordMX:
		m["content"], m["priority"] = d.Target, d.Pref
	case apiv1.RecordSRV:
		m["data"] = map[string]any{"priority": d.Priority, "weight": d.Weight, "port": d.Port, "target": d.Target}
	case apiv1.RecordCAA:
		m["data"] = map[string]any{"flags": d.CAAFlags, "tag": d.CAATag, "value": d.CAAValue}
	case apiv1.RecordTXT:
		// Quoted, so text starting with a quote stays as typed.
		m["content"] = quoteChunks(d.Text, false)
	default:
		m["content"] = d.String(t)
	}
	return m
}

// writeSet patches records that stay (keeping their comment, tags and
// settings), reuses records for new values, creates the rest and deletes
// what is left over. Cloudflare has no conditional write: the set was
// re-read just before.
func (c *cloudflare) writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error {
	var have []cfRec
	if cur != nil {
		have, _ = cur.native.([]cfRec)
	}
	base := c.recordsPath(z)
	type op struct {
		method, path string
		body         any
	}
	var ops []op
	used := make([]bool, len(have))
	if want != nil {
		var rest []string
		for _, v := range want.Values {
			found := -1
			for i, r := range have {
				if cv, err := apiv1.NormalizeRecordValue(apiv1.RecordType(want.Type), r.value()); !used[i] && err == nil && cv == v {
					found = i
					break
				}
			}
			if found < 0 {
				rest = append(rest, v)
				continue
			}
			used[found] = true
			r := have[found]
			ttl, wantTTL := r.TTL, want.TTL
			if wantTTL == 0 {
				wantTTL = 1
			}
			px := r.Proxied != nil && *r.Proxied
			if ttl != wantTTL || (want.Proxied != nil && px != *want.Proxied) {
				ops = append(ops, op{http.MethodPatch, base + "/" + url.PathEscape(r.ID), cfBody(want, v)})
			}
		}
		for _, v := range rest {
			reuse := -1
			for i := range have {
				if !used[i] {
					reuse = i
					break
				}
			}
			if reuse >= 0 {
				used[reuse] = true
				ops = append(ops, op{http.MethodPatch, base + "/" + url.PathEscape(have[reuse].ID), cfBody(want, v)})
				continue
			}
			ops = append(ops, op{http.MethodPost, base, cfBody(want, v)})
		}
	}
	for i, r := range have {
		if !used[i] {
			ops = append(ops, op{http.MethodDelete, base + "/" + url.PathEscape(r.ID), nil})
		}
	}
	for i, o := range ops {
		err := c.do(ctx, o.method, o.path, o.body, nil)
		if err != nil && o.method == http.MethodDelete && statusOf(err) == 404 {
			err = nil
		}
		if err != nil {
			if o.method == http.MethodPatch && statusOf(err) == 404 {
				// The record was deleted since the set was read.
				err = apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed at Cloudflare since it was read: "+truncate(err.Error(), 300))
			}
			if i > 0 {
				return fmt.Errorf("%d of %d Cloudflare record changes of this set were made before: %w", i, len(ops), err)
			}
			return err
		}
	}
	return nil
}
