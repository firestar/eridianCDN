package dnstest

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/dns/dnsmessage"

	"eridian/internal/acmedns"
)

// The provider API and DNS handlers over the record store of records.go.
func xmlUnmarshal(b []byte, v any) error { return xml.Unmarshal(b, v) }

// editTypes are the types the HTTP mocks accept in writes.
var editTypes = []string{"A", "AAAA", "CNAME", "MX", "TXT", "NS", "SRV", "CAA"}

func (s *Server) pageSize(asked, def int) int {
	n := asked
	if n <= 0 {
		n = def
	}
	if s.page > 0 && s.page < n {
		n = s.page
	}
	return n
}

// rateLimited answers HTTP 429 while RateLimit is set.
func (s *Server) rateLimited(w http.ResponseWriter, p string) bool {
	if s.rateLimit <= 0 || strings.HasPrefix(p, "/aad/") || p == "/gtoken" {
		return false
	}
	s.rateLimit--
	s.count("ratelimited")
	w.Header().Set("Retry-After", "0")
	if strings.HasPrefix(p, "/r53/") {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `<ErrorResponse><Error><Code>Throttling</Code><Message>Rate exceeded</Message></Error></ErrorResponse>`)
		return true
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"success": false, "errors": []any{map[string]any{"code": 971, "message": "Please wait and consider throttling your request speed"}},
		"error": map[string]any{"code": "TooManyRequests", "message": "Rate exceeded", "status": "RESOURCE_EXHAUSTED"}})
	return true
}

// -- Cloudflare --

func (s *Server) cfJSON(name, typ string, r rec) map[string]any {
	tags := r.tags
	if tags == nil {
		tags = []string{}
	}
	settings := map[string]bool{}
	for k, v := range r.settings {
		settings[k] = v
	}
	m := map[string]any{"id": r.id, "type": typ, "name": name, "content": r.value, "ttl": r.ttl, "proxied": r.proxied, "comment": r.comment,
		"tags": tags, "settings": settings, "modified_on": fmt.Sprintf("2026-12-24T00:%02d:%02dZ", r.mod/60%60, r.mod%60)}
	f := strings.Fields(r.value)
	switch {
	case typ == "TXT":
		m["content"] = quote(r.value, false)
	case typ == "MX" && len(f) == 2:
		m["priority"], m["content"] = atoi(f[0]), f[1]
	case typ == "SRV" && len(f) == 4:
		m["priority"], m["content"] = atoi(f[0]), strings.Join(f[1:], " ")
		m["data"] = map[string]any{"priority": atoi(f[0]), "weight": atoi(f[1]), "port": atoi(f[2]), "target": f[3]}
	case typ == "CAA":
		fl, tag, val := caa(r.value)
		m["data"] = map[string]any{"flags": fl, "tag": tag, "value": val}
	}
	return m
}

type cfIn struct {
	Type, Name string
	Content    *string
	Comment    *string
	TTL        int
	Proxied    *bool
	Priority   *int
	Data       json.RawMessage
	Tags       []string
}

// value is the canonical value a create or patch sends.
func (in cfIn) value(typ string) (string, bool) {
	content := ""
	if in.Content != nil {
		content = *in.Content
	}
	prio := 0
	if in.Priority != nil {
		prio = *in.Priority
	}
	switch typ {
	case "MX":
		if in.Content == nil {
			return "", false
		}
		return fmt.Sprintf("%d %s", prio, undot("CNAME", content)), true
	case "SRV":
		var d struct {
			Priority, Weight, Port int
			Target                 string
		}
		if json.Unmarshal(in.Data, &d) != nil || d.Target == "" {
			return "", false
		}
		return fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, undot("CNAME", d.Target)), true
	case "CAA":
		var d struct {
			Flags      int
			Tag, Value string
		}
		if json.Unmarshal(in.Data, &d) != nil || d.Tag == "" {
			return "", false
		}
		return fmt.Sprintf("%d %s %q", d.Flags, d.Tag, d.Value), true
	case "TXT":
		return unquote(content, false), in.Content != nil
	case "CNAME", "NS":
		return undot(typ, content), in.Content != nil
	}
	return content, in.Content != nil
}

func (s *Server) cloudflare(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	cfErr := func(status, code int, msg string) {
		writeJSON(w, status, map[string]any{"success": false, "errors": []any{map[string]any{"code": code, "message": msg}}, "result": nil})
	}
	ok := func(v any) { writeJSON(w, 200, map[string]any{"success": true, "errors": []any{}, "result": v}) }
	if r.Header.Get("Authorization") != "Bearer "+s.CloudflareToken {
		cfErr(403, 10000, "Authentication error")
		return
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/user/tokens/verify":
		if s.CloudflareAccountToken {
			// Like Cloudflare for account-owned tokens (cfat_...).
			cfErr(401, 1000, "Invalid API Token")
			return
		}
		ok(map[string]any{"id": "tok1", "status": "active"})
	case p == "/zones":
		var out []any
		for _, z := range s.Zones {
			if z == r.URL.Query().Get("name") {
				out = append(out, map[string]any{"id": "cfzone-" + z, "name": z})
			}
		}
		ok(out)
	case len(parts) >= 3 && parts[0] == "zones" && parts[2] == "dns_records":
		zone := strings.TrimPrefix(parts[1], "cfzone-")
		if !slices.Contains(s.Zones, zone) {
			cfErr(404, 7003, "Could not route to /zones/"+parts[1])
			return
		}
		if r.Method != http.MethodGet && !s.writeHook() {
			cfErr(403, 10000, "Authentication error: this API token may not edit DNS records")
			return
		}
		switch {
		case r.Method == http.MethodGet && len(parts) == 3:
			s.cfList(w, r, zone)
		case r.Method == http.MethodPost && len(parts) == 3:
			var in cfIn
			_ = json.Unmarshal(body, &in)
			n := norm(in.Name)
			v, good := in.value(in.Type)
			if !slices.Contains(editTypes, in.Type) || !good || (n != zone && !strings.HasSuffix(n, "."+zone)) {
				cfErr(400, 9000, "DNS name is invalid")
				return
			}
			s.count("cf.create")
			rc := s.addRec(n, in.Type, v, in.TTL)
			if in.Comment != nil {
				rc.comment = *in.Comment
			}
			rc.proxied = in.Proxied != nil && *in.Proxied
			rc.tags = in.Tags
			ok(map[string]any{"id": rc.id})
		case r.Method == http.MethodPatch && len(parts) == 4:
			name, typ, rc := s.byID(parts[3])
			if rc == nil {
				cfErr(404, 81044, "Record does not exist.")
				return
			}
			var in cfIn
			_ = json.Unmarshal(body, &in)
			if v, good := in.value(typ); good {
				rc.value = v
			}
			if in.TTL > 0 {
				rc.ttl = in.TTL
			}
			if in.Proxied != nil {
				rc.proxied = *in.Proxied
			}
			if in.Comment != nil {
				rc.comment = *in.Comment
			}
			if in.Tags != nil {
				rc.tags = in.Tags
			}
			s.n++
			rc.mod = s.n
			s.count("cf.patch")
			ok(s.cfJSON(name, typ, *rc))
		case r.Method == http.MethodDelete && len(parts) == 4:
			name, typ, rc := s.byID(parts[3])
			if rc == nil {
				cfErr(404, 81044, "Record does not exist.")
				return
			}
			id := rc.id
			s.setList(name, typ, slices.DeleteFunc(slices.Clone(s.list(name, typ)), func(x rec) bool { return x.id == id }))
			s.count("cf.delete")
			ok(map[string]any{"id": id})
		default:
			cfErr(405, 10000, "method not allowed")
		}
	default:
		cfErr(404, 7000, "No route for that URI")
	}
}

func (s *Server) cfList(w http.ResponseWriter, r *http.Request, zone string) {
	q := r.URL.Query()
	typ, name := q.Get("type"), norm(q.Get("name"))
	var all []any
	for _, k := range s.keys(zone) {
		if (typ != "" && k.typ != typ) || (name != "" && k.name != name) {
			continue
		}
		if typ == "" && name == "" && (k.typ == "SOA" || (k.typ == "NS" && k.name == zone)) {
			continue // Cloudflare's own SOA and nameservers are not records
		}
		for _, x := range s.list(k.name, k.typ) {
			all = append(all, s.cfJSON(k.name, k.typ, x))
		}
	}
	per := s.pageSize(atoi(q.Get("per_page")), 100)
	page := max(atoi(q.Get("page")), 1)
	pages := max((len(all)+per-1)/per, 1)
	lo, hi := min((page-1)*per, len(all)), min(page*per, len(all))
	s.count("cf.list")
	out := all[lo:hi]
	if out == nil {
		out = []any{}
	}
	writeJSON(w, 200, map[string]any{"success": true, "errors": []any{}, "result": out,
		"result_info": map[string]int{"page": page, "per_page": per, "total_pages": pages, "count": len(out), "total_count": len(all)}})
}

// -- Route 53 --

type r53Out struct {
	name, typ, ident string
	xml              string
}

func r53Name(n string) string {
	if strings.HasPrefix(n, "*.") || n == "*" {
		n = `\052` + n[1:]
	}
	return n + "."
}

func r53Key(name, typ, ident string) string {
	ls := strings.Split(name, ".")
	slices.Reverse(ls)
	return strings.Join(ls, ".") + " " + typ + " " + ident
}

func (s *Server) r53Sets(zone string) []r53Out {
	var out []r53Out
	for _, k := range s.keys(zone) {
		rs := s.list(k.name, k.typ)
		f := s.feat[akey(k.name, k.typ)]
		head := "<ResourceRecordSet><Name>" + xmlEsc(r53Name(k.name)) + "</Name><Type>" + k.typ + "</Type>"
		recs := func() string {
			b := "<TTL>" + strconv.Itoa(ttlOf(rs)) + "</TTL><ResourceRecords>"
			for _, x := range rs {
				v := dot(k.typ, x.value)
				if k.typ == "TXT" {
					v = quote(x.value, true)
				}
				b += "<ResourceRecord><Value>" + xmlEsc(v) + "</Value></ResourceRecord>"
			}
			return b + "</ResourceRecords>"
		}
		switch {
		case f.AliasTarget != "":
			out = append(out, r53Out{k.name, k.typ, "", head + "<AliasTarget><HostedZoneId>" + f.AliasZone + "</HostedZoneId><DNSName>" +
				xmlEsc(f.AliasTarget+".") + "</DNSName><EvaluateTargetHealth>false</EvaluateTargetHealth></AliasTarget></ResourceRecordSet>"})
		case f.Weighted:
			for _, id := range []string{"blue", "green"} {
				out = append(out, r53Out{k.name, k.typ, id, head + "<SetIdentifier>" + id + "</SetIdentifier><Weight>50</Weight>" + recs() + "</ResourceRecordSet>"})
			}
		default:
			out = append(out, r53Out{k.name, k.typ, "", head + recs() + "</ResourceRecordSet>"})
		}
	}
	slices.SortFunc(out, func(a, b r53Out) int {
		return strings.Compare(r53Key(a.name, a.typ, a.ident), r53Key(b.name, b.typ, b.ident))
	})
	return out
}

func xmlEsc(v string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(v)
}

func r53Unescape(n string) string { return norm(strings.ReplaceAll(n, `\052`, "*")) }

func (s *Server) route53(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	xmlErr := func(status int, code, msg string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>`, code, xmlEsc(msg))
	}
	// Verify SigV4 by recomputing it over the request as received.
	chk, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for k, vs := range r.Header {
		if strings.EqualFold(k, "content-type") || strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			chk.Header[k] = vs
		}
	}
	if !strings.Contains(r.Header.Get("Authorization"), "Credential="+s.AWSKeyID+"/") ||
		r.Header.Get("Authorization") != acmedns.SigV4(chk, body, s.AWSKeyID, s.AWSSecret, "us-east-1", "route53") {
		xmlErr(403, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.")
		return
	}
	zoneID := func(z string) string { return "Z" + strings.ToUpper(strings.ReplaceAll(z, ".", "")) }
	byID := func(id string) string {
		for _, z := range s.Zones {
			if zoneID(z) == id {
				return z
			}
		}
		return ""
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/hostedzone" && r.Method == http.MethodGet:
		fmt.Fprint(w, `<ListHostedZonesResponse><HostedZones></HostedZones><IsTruncated>false</IsTruncated><MaxItems>1</MaxItems></ListHostedZonesResponse>`)
	case p == "/hostedzonesbyname":
		var b strings.Builder
		for _, z := range s.Zones {
			if z >= norm(r.URL.Query().Get("dnsname")) {
				fmt.Fprintf(&b, `<HostedZone><Id>/hostedzone/%s</Id><Name>%s.</Name><Config><PrivateZone>false</PrivateZone></Config></HostedZone>`, zoneID(z), z)
			}
		}
		fmt.Fprintf(w, `<ListHostedZonesByNameResponse><HostedZones>%s</HostedZones></ListHostedZonesByNameResponse>`, b.String())
	case len(parts) == 2 && parts[0] == "hostedzone":
		z := byID(parts[1])
		if z == "" {
			xmlErr(404, "NoSuchHostedZone", "No hosted zone found with ID: "+parts[1])
			return
		}
		fmt.Fprintf(w, `<GetHostedZoneResponse><HostedZone><Id>/hostedzone/%s</Id><Name>%s.</Name></HostedZone></GetHostedZoneResponse>`, parts[1], z)
	case len(parts) == 3 && parts[0] == "hostedzone" && parts[2] == "rrset" && r.Method == http.MethodGet:
		z := byID(parts[1])
		if z == "" {
			xmlErr(404, "NoSuchHostedZone", "No hosted zone found with ID: "+parts[1])
			return
		}
		q := r.URL.Query()
		max := s.pageSize(atoi(q.Get("maxitems")), 300)
		sets := s.r53Sets(z)
		start := 0
		if n := q.Get("name"); n != "" {
			key := r53Key(r53Unescape(n), q.Get("type"), q.Get("identifier"))
			start = len(sets)
			for i, x := range sets {
				if r53Key(x.name, x.typ, x.ident) >= key {
					start = i
					break
				}
			}
		}
		end := min(start+max, len(sets))
		var b strings.Builder
		b.WriteString(`<ListResourceRecordSetsResponse><ResourceRecordSets>`)
		for _, x := range sets[start:end] {
			b.WriteString(x.xml)
		}
		b.WriteString(`</ResourceRecordSets>`)
		if end < len(sets) {
			nx := sets[end]
			fmt.Fprintf(&b, `<IsTruncated>true</IsTruncated><NextRecordName>%s</NextRecordName><NextRecordType>%s</NextRecordType>`, xmlEsc(r53Name(nx.name)), nx.typ)
			if nx.ident != "" {
				fmt.Fprintf(&b, `<NextRecordIdentifier>%s</NextRecordIdentifier>`, nx.ident)
			}
		} else {
			b.WriteString(`<IsTruncated>false</IsTruncated>`)
		}
		fmt.Fprintf(&b, `<MaxItems>%d</MaxItems></ListResourceRecordSetsResponse>`, max)
		s.count("r53.list")
		fmt.Fprint(w, b.String())
	case len(parts) == 3 && parts[0] == "hostedzone" && parts[2] == "rrset" && r.Method == http.MethodPost:
		s.r53Change(w, byID(parts[1]), body, xmlErr)
	case len(parts) == 2 && parts[0] == "change":
		st := "INSYNC"
		if s.changes[parts[1]] > 0 {
			s.changes[parts[1]]--
			st = "PENDING"
		}
		fmt.Fprintf(w, `<GetChangeResponse><ChangeInfo><Id>/change/%s</Id><Status>%s</Status></ChangeInfo></GetChangeResponse>`, parts[1], st)
	default:
		xmlErr(404, "NotFound", p)
	}
}

func (s *Server) r53Change(w http.ResponseWriter, z string, body []byte, xmlErr func(int, string, string)) {
	var req struct {
		Changes []struct {
			Action string `xml:"Action"`
			Set    struct {
				Name          string    `xml:"Name"`
				Type          string    `xml:"Type"`
				TTL           *int      `xml:"TTL"`
				SetIdentifier string    `xml:"SetIdentifier"`
				Values        []string  `xml:"ResourceRecords>ResourceRecord>Value"`
				Alias         *struct{} `xml:"AliasTarget"`
			} `xml:"ResourceRecordSet"`
		} `xml:"ChangeBatch>Changes>Change"`
	}
	if z == "" || xmlUnmarshal(body, &req) != nil || len(req.Changes) == 0 {
		xmlErr(400, "InvalidInput", "bad change batch")
		return
	}
	if !s.writeHook() {
		xmlErr(403, "AccessDenied", "User is not authorized to perform: route53:ChangeResourceRecordSets")
		return
	}
	type staged struct {
		exists bool
		ttl    int
		vals   []string
	}
	state := map[mkey]*staged{}
	var order []mkey
	for _, c := range req.Changes {
		n, typ := r53Unescape(c.Set.Name), c.Set.Type
		if n != z && !strings.HasSuffix(n, "."+z) {
			xmlErr(400, "InvalidChangeBatch", "name outside zone")
			return
		}
		k := mkey{n, typ}
		st := state[k]
		if st == nil {
			rs := s.list(n, typ)
			st = &staged{exists: len(rs) > 0, ttl: ttlOf(rs), vals: sortedValues(rs)}
			state[k] = st
			order = append(order, k)
		}
		var vals []string
		for _, v := range c.Set.Values {
			if typ == "TXT" {
				vals = append(vals, unquote(v, true))
			} else {
				vals = append(vals, undot(typ, v))
			}
		}
		slices.Sort(vals)
		vals = slices.Compact(vals)
		ttl := 0
		if c.Set.TTL != nil {
			ttl = *c.Set.TTL
		}
		desc := fmt.Sprintf("[name='%s', type='%s']", r53Name(n), typ)
		f := s.feat[akey(n, typ)]
		switch c.Action {
		case "CREATE":
			if st.exists {
				xmlErr(400, "InvalidChangeBatch", "Tried to create resource record set "+desc+" but it already exists")
				return
			}
			*st = staged{exists: true, ttl: ttl, vals: vals}
		case "DELETE":
			switch {
			case !st.exists:
				xmlErr(400, "InvalidChangeBatch", "Tried to delete resource record set "+desc+" but it was not found")
				return
			case (f.AliasTarget != "") != (c.Set.Alias != nil) || f.Weighted != (c.Set.SetIdentifier != ""),
				f.AliasTarget == "" && (!slices.Equal(vals, st.vals) || (c.Set.TTL != nil && ttl != st.ttl)):
				xmlErr(400, "InvalidChangeBatch", "Tried to delete resource record set "+desc+" but the values provided do not match the current values")
				return
			}
			*st = staged{}
		case "UPSERT":
			*st = staged{exists: true, ttl: ttl, vals: vals}
		default:
			xmlErr(400, "InvalidInput", "bad action")
			return
		}
	}
	for _, k := range order {
		st := state[k]
		if !st.exists {
			s.delSet(k.name, k.typ)
			continue
		}
		s.putSet(k.name, k.typ, st.vals, st.ttl)
		delete(s.feat, akey(k.name, k.typ))
	}
	s.count("r53.change")
	s.n++
	id := fmt.Sprintf("C%04d", s.n)
	s.changes[id] = 1
	fmt.Fprintf(w, `<ChangeResourceRecordSetsResponse><ChangeInfo><Id>/change/%s</Id><Status>PENDING</Status></ChangeInfo></ChangeResourceRecordSetsResponse>`, id)
}

// -- Azure --

var azFields = map[string]string{"A": "ARecords", "AAAA": "AAAARecords", "CNAME": "CNAMERecord", "MX": "MXRecords", "NS": "NSRecords",
	"SRV": "SRVRecords", "TXT": "TXTRecords", "CAA": "CAARecords", "PTR": "PTRRecords", "SOA": "SOARecord"}

func (s *Server) azJSON(prefix, zone, name, typ string) map[string]any {
	rs := s.list(name, typ)
	rel := "@"
	if name != zone {
		rel = strings.TrimSuffix(name, "."+zone)
	}
	props := map[string]any{"TTL": ttlOf(rs), "fqdn": name + ".", "provisioningState": "Succeeded"}
	var recs []any
	for _, x := range rs {
		f := strings.Fields(x.value)
		switch typ {
		case "A":
			recs = append(recs, map[string]string{"ipv4Address": x.value})
		case "AAAA":
			recs = append(recs, map[string]string{"ipv6Address": x.value})
		case "MX":
			recs = append(recs, map[string]any{"preference": atoi(f[0]), "exchange": f[1]})
		case "NS":
			recs = append(recs, map[string]string{"nsdname": x.value})
		case "PTR":
			recs = append(recs, map[string]string{"ptrdname": x.value})
		case "SRV":
			recs = append(recs, map[string]any{"priority": atoi(f[0]), "weight": atoi(f[1]), "port": atoi(f[2]), "target": f[3]})
		case "TXT":
			var chunks []string
			v := x.value
			for len(v) > 255 {
				chunks, v = append(chunks, v[:255]), v[255:]
			}
			recs = append(recs, map[string]any{"value": append(chunks, v)})
		case "CAA":
			fl, tag, val := caa(x.value)
			recs = append(recs, map[string]any{"flags": fl, "tag": tag, "value": val})
		}
	}
	switch {
	case typ == "CNAME" && len(rs) > 0:
		props["CNAMERecord"] = map[string]string{"cname": rs[0].value}
	case typ == "SOA" && len(rs) > 0:
		f := strings.Fields(rs[0].value)
		props["SOARecord"] = map[string]any{"host": f[0], "email": f[1], "serialNumber": atoi(f[2]), "refreshTime": atoi(f[3]), "retryTime": atoi(f[4]),
			"expireTime": atoi(f[5]), "minimumTTL": atoi(f[6])}
	case azFields[typ] != "":
		props[azFields[typ]] = recs
	}
	f := s.feat[akey(name, typ)]
	if f.AzureMetadata != nil {
		props["metadata"] = f.AzureMetadata
	}
	if f.AzureTarget != "" {
		props["targetResource"] = map[string]string{"id": f.AzureTarget}
	}
	return map[string]any{"id": prefix + zone + "/" + typ + "/" + rel, "name": rel, "type": "Microsoft.Network/dnszones/" + typ,
		"etag": s.etag(name, typ), "properties": props}
}

// azValues reads the records of a PUT body.
func azValues(typ string, props map[string]json.RawMessage) []string {
	raw := props[azFields[typ]]
	var out []string
	switch typ {
	case "A", "AAAA":
		var xs []map[string]string
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, x["ipv4Address"]+x["ipv6Address"])
		}
	case "CNAME":
		var x map[string]string
		if json.Unmarshal(raw, &x) == nil && x["cname"] != "" {
			out = append(out, undot("CNAME", x["cname"]))
		}
	case "MX":
		var xs []struct {
			Preference int
			Exchange   string
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, fmt.Sprintf("%d %s", x.Preference, undot("CNAME", x.Exchange)))
		}
	case "NS":
		var xs []map[string]string
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, undot("NS", x["nsdname"]))
		}
	case "SRV":
		var xs []struct {
			Priority, Weight, Port int
			Target                 string
		}
		_ = json.Unmarshal(raw, &xs)
		for _, x := range xs {
			out = append(out, fmt.Sprintf("%d %d %d %s", x.Priority, x.Weight, x.Port, undot("CNAME", x.Target)))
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
	}
	return out
}

func (s *Server) azure(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	azErr := func(status int, code, msg string) {
		writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
	}
	if r.Header.Get("Authorization") != "Bearer az-access-"+s.AzureClient {
		azErr(401, "InvalidAuthenticationToken", "The access token is invalid.")
		return
	}
	if r.URL.Query().Get("api-version") == "" {
		azErr(400, "MissingApiVersionParameter", "api-version required")
		return
	}
	prefix := "/subscriptions/" + s.AzureSub + "/resourceGroups/" + s.AzureRG + "/providers/Microsoft.Network/dnsZones/"
	rest, ok := strings.CutPrefix(p, prefix)
	notFound := func() { azErr(404, "ResourceNotFound", "not found: "+p) }
	if !ok {
		notFound()
		return
	}
	parts := strings.Split(rest, "/")
	zone := parts[0]
	if !slices.Contains(s.Zones, zone) {
		notFound()
		return
	}
	if len(parts) == 1 {
		writeJSON(w, 200, map[string]any{"id": prefix + zone, "name": zone})
		return
	}
	if len(parts) == 2 && parts[1] == "recordsets" && r.Method == http.MethodGet {
		q := r.URL.Query()
		top := s.pageSize(atoi(q.Get("$top")), 100)
		skip := atoi(q.Get("$skipToken"))
		var all []any
		for _, k := range s.keys(zone) {
			all = append(all, s.azJSON(prefix, zone, k.name, k.typ))
		}
		lo, hi := min(skip, len(all)), min(skip+top, len(all))
		out := map[string]any{"value": append([]any{}, all[lo:hi]...)}
		if hi < len(all) {
			out["nextLink"] = fmt.Sprintf("http://%s/arm%s%s/recordsets?api-version=%s&$top=%d&$skipToken=%d", r.Host, prefix, zone, q.Get("api-version"), top, hi)
		}
		s.count("azure.list")
		writeJSON(w, 200, out)
		return
	}
	if len(parts) != 3 || azFields[parts[1]] == "" {
		notFound()
		return
	}
	typ := parts[1]
	name := zone
	if parts[2] != "@" {
		name = norm(parts[2]) + "." + zone
	}
	exists := len(s.list(name, typ)) > 0 || s.feat[akey(name, typ)].AzureTarget != ""
	precondition := func() bool {
		if m := r.Header.Get("If-Match"); m != "" && (!exists || m != s.etag(name, typ)) {
			azErr(412, "PreconditionFailed", "The etag does not match: the record set was changed")
			return false
		}
		if r.Header.Get("If-None-Match") == "*" && exists {
			azErr(412, "PreconditionFailed", "The record set already exists")
			return false
		}
		return true
	}
	switch r.Method {
	case http.MethodGet:
		if !exists {
			notFound()
			return
		}
		writeJSON(w, 200, s.azJSON(prefix, zone, name, typ))
	case http.MethodPut:
		if !s.writeHook() {
			azErr(403, "AuthorizationFailed", "The client does not have authorization to perform action 'Microsoft.Network/dnszones/"+typ+"/write'")
			return
		}
		exists = len(s.list(name, typ)) > 0 || s.feat[akey(name, typ)].AzureTarget != ""
		if !precondition() {
			return
		}
		var in struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		var ttl int
		if json.Unmarshal(body, &in) != nil || json.Unmarshal(in.Properties["TTL"], &ttl) != nil {
			azErr(400, "BadRequest", "bad body")
			return
		}
		vs := azValues(typ, in.Properties)
		if len(vs) == 0 {
			azErr(400, "BadRequest", "bad body")
			return
		}
		f := s.feat[akey(name, typ)]
		f.AzureMetadata = nil
		if md := in.Properties["metadata"]; len(md) > 0 {
			_ = json.Unmarshal(md, &f.AzureMetadata)
		}
		s.putSet(name, typ, vs, ttl)
		s.feat[akey(name, typ)] = f
		s.count("azure.put")
		writeJSON(w, 200, s.azJSON(prefix, zone, name, typ))
	case http.MethodDelete:
		if !s.writeHook() {
			azErr(403, "AuthorizationFailed", "The client does not have authorization to perform action 'Microsoft.Network/dnszones/"+typ+"/delete'")
			return
		}
		exists = len(s.list(name, typ)) > 0 || s.feat[akey(name, typ)].AzureTarget != ""
		if !precondition() {
			return
		}
		s.delSet(name, typ)
		s.count("azure.delete")
		w.WriteHeader(200)
	}
}

// -- Google --

func (s *Server) gJSON(name, typ string) map[string]any {
	rs := s.list(name, typ)
	m := map[string]any{"kind": "dns#resourceRecordSet", "name": name + ".", "type": typ, "ttl": ttlOf(rs)}
	if f := s.feat[akey(name, typ)]; f.GoogleRouting != "" {
		m["routingPolicy"] = json.RawMessage(f.GoogleRouting)
		return m
	}
	m["rrdatas"] = gDatas(typ, rs)
	return m
}

func gDatas(typ string, rs []rec) []string {
	var d []string
	for _, x := range rs {
		if typ == "TXT" {
			d = append(d, quote(x.value, false))
		} else {
			d = append(d, dot(typ, x.value))
		}
	}
	return d
}

func (s *Server) google(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	gErr := func(status int, msg string) {
		writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg, "status": http.StatusText(status)}})
	}
	if r.Header.Get("Authorization") != "Bearer g-access-1" {
		gErr(401, "Request had invalid authentication credentials.")
		return
	}
	prefix := "/projects/" + s.GoogleProject + "/managedZones"
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok {
		gErr(403, "The caller does not have permission")
		return
	}
	mz := func(z string) string { return "mz-" + strings.ReplaceAll(z, ".", "-") }
	zoneOf := func(id string) string {
		for _, z := range s.Zones {
			if mz(z) == id {
				return z
			}
		}
		return ""
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		var out []any
		for _, z := range s.Zones {
			if z+"." == r.URL.Query().Get("dnsName") {
				out = append(out, map[string]any{"name": mz(z), "dnsName": z + ".", "visibility": "public"})
			}
		}
		writeJSON(w, 200, map[string]any{"managedZones": out})
	case len(parts) == 2 && parts[1] == "rrsets":
		z := zoneOf(parts[0])
		if z == "" {
			gErr(404, "The 'parameters.managedZone' resource named '"+parts[0]+"' does not exist.")
			return
		}
		q := r.URL.Query()
		out := []any{}
		if name := norm(q.Get("name")); name != "" {
			for _, k := range s.keys(z) {
				if k.name == name && (q.Get("type") == "" || k.typ == q.Get("type")) {
					out = append(out, s.gJSON(k.name, k.typ))
				}
			}
			writeJSON(w, 200, map[string]any{"rrsets": out})
			return
		}
		for _, k := range s.keys(z) {
			out = append(out, s.gJSON(k.name, k.typ))
		}
		per := s.pageSize(atoi(q.Get("maxResults")), 1000)
		lo := min(atoi(q.Get("pageToken")), len(out))
		hi := min(lo+per, len(out))
		res := map[string]any{"rrsets": out[lo:hi]}
		if hi < len(out) {
			res["nextPageToken"] = strconv.Itoa(hi)
		}
		s.count("google.list")
		writeJSON(w, 200, res)
	case len(parts) == 2 && parts[1] == "changes" && r.Method == http.MethodPost:
		z := zoneOf(parts[0])
		type gSet struct {
			Name          string          `json:"name"`
			Type          string          `json:"type"`
			TTL           int             `json:"ttl"`
			RRDatas       []string        `json:"rrdatas"`
			RoutingPolicy json.RawMessage `json:"routingPolicy"`
		}
		var in struct {
			Additions, Deletions []gSet
		}
		if z == "" || json.Unmarshal(body, &in) != nil {
			gErr(400, "bad change")
			return
		}
		if !s.writeHook() {
			gErr(403, "Forbidden: the caller does not have permission dns.changes.create")
			return
		}
		for _, d := range in.Deletions {
			rs := s.list(norm(d.Name), d.Type)
			if len(rs) == 0 || !slices.Equal(gDatas(d.Type, rs), d.RRDatas) || (d.TTL != 0 && d.TTL != ttlOf(rs)) {
				gErr(412, "The resource record set to delete does not match the existing one")
				return
			}
		}
		deleted := func(a gSet) bool {
			return slices.ContainsFunc(in.Deletions, func(d gSet) bool { return norm(d.Name) == norm(a.Name) && d.Type == a.Type })
		}
		for _, a := range in.Additions {
			if !deleted(a) && len(s.list(norm(a.Name), a.Type)) > 0 {
				gErr(409, "The resource record set already exists")
				return
			}
		}
		for _, d := range in.Deletions {
			if !slices.ContainsFunc(in.Additions, func(a gSet) bool { return norm(d.Name) == norm(a.Name) && d.Type == a.Type }) {
				s.delSet(norm(d.Name), d.Type)
			}
		}
		for _, a := range in.Additions {
			n := norm(a.Name)
			var vs []string
			for _, v := range a.RRDatas {
				if a.Type == "TXT" {
					vs = append(vs, unquote(v, false))
				} else {
					vs = append(vs, undot(a.Type, v))
				}
			}
			s.putSet(n, a.Type, vs, a.TTL)
			f := s.feat[akey(n, a.Type)]
			f.GoogleRouting = string(a.RoutingPolicy)
			if f.GoogleRouting == "null" {
				f.GoogleRouting = ""
			}
			s.feat[akey(n, a.Type)] = f
		}
		s.count("google.change")
		writeJSON(w, 200, map[string]any{"id": "1", "status": "pending"})
	default:
		gErr(404, "not found")
	}
}

// -- DNS --

// handleTCP answers one TCP message: zone transfers in several messages.
func (s *Server) handleTCP(msg []byte) [][]byte {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil
	}
	qs, err := p.AllQuestions()
	if err == nil && len(qs) == 1 && qs[0].Type == 252 && h.OpCode == 0 {
		return s.axfr(msg, h, qs)
	}
	if out := s.handleDNS(msg); out != nil {
		return [][]byte{out}
	}
	return nil
}

func (s *Server) axfr(msg []byte, h dnsmessage.Header, qs []dnsmessage.Question) [][]byte {
	reqMAC, alg, ok := s.requestTSIG(msg)
	if !ok {
		s.mu.Lock()
		s.count("rfc2136.badsig")
		s.mu.Unlock()
		return [][]byte{reply(h, qs, 9, nil)}
	}
	zone := norm(qs[0].Name.String())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		return [][]byte{reply(h, qs, dnsmessage.RCodeServerFailure, nil)}
	}
	if s.refuseAXFR || !slices.Contains(s.Zones, zone) {
		return [][]byte{reply(h, qs, dnsmessage.RCodeRefused, nil)}
	}
	s.count("rfc2136.axfr")
	type one struct {
		name, typ, value string
		ttl              int
	}
	soa := s.list(zone, "SOA")
	var all []one
	if len(soa) > 0 {
		all = append(all, one{zone, "SOA", soa[0].value, soa[0].ttl})
	}
	for _, k := range s.keys(zone) {
		if k.typ == "SOA" {
			continue
		}
		for _, x := range s.list(k.name, k.typ) {
			all = append(all, one{k.name, k.typ, x.value, x.ttl})
		}
	}
	if len(soa) > 0 {
		all = append(all, one{zone, "SOA", soa[0].value, soa[0].ttl})
	}
	per := 50
	if s.page > 0 {
		per = s.page
	}
	var out [][]byte
	for i := 0; i < len(all) || i == 0; i += per {
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true})
		_ = b.StartQuestions()
		if i == 0 {
			_ = b.Question(qs[0])
		}
		_ = b.StartAnswers()
		for _, x := range all[i:min(i+per, len(all))] {
			n, err := dnsmessage.NewName(x.name + ".")
			if err != nil {
				continue
			}
			_ = acmedns.AppendRecord(&b, dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: uint32(x.ttl)}, x.typ, x.value)
		}
		m, _ := b.Finish()
		out = append(out, m)
		if len(all) == 0 {
			break
		}
	}
	return s.signTransfer(out, reqMAC, alg)
}

func (s *Server) handleDNS(msg []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil
	}
	qs, err := p.AllQuestions()
	if err != nil || len(qs) != 1 {
		return reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	s.mu.Lock()
	failing := s.failing
	s.mu.Unlock()
	if failing {
		return reply(h, qs, dnsmessage.RCodeServerFailure, nil)
	}
	if h.OpCode == 5 {
		return s.handleUpdate(msg, h, qs, &p)
	}
	q := qs[0]
	name := norm(q.Name.String())
	if !s.inZone(name) {
		return reply(h, qs, dnsmessage.RCodeRefused, nil)
	}
	typ := acmedns.TypeName(q.Type)
	s.mu.Lock()
	var rs []rec
	if typ == "TXT" {
		for _, x := range s.recs[name] {
			if v := s.visible(name); slices.Contains(v, x.value) {
				rs = append(rs, x)
			}
		}
	} else {
		rs = slices.Clone(s.list(name, typ))
	}
	s.count("dns.query")
	s.mu.Unlock()
	if typ == "A" || typ == "AAAA" {
		slices.SortFunc(rs, func(a, b rec) int { return strings.Compare(a.value, b.value) })
	}
	return reply(h, qs, dnsmessage.RCodeSuccess, func(b *dnsmessage.Builder) {
		for _, x := range rs {
			ttl := x.ttl
			if ttl <= 0 {
				ttl = 60
			}
			_ = acmedns.AppendRecord(b, dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: uint32(ttl)}, typ, x.value)
		}
	})
}

// handleUpdate applies an RFC 2136 update after verifying its TSIG:
// prerequisites (RRset exists with these records, RRset does or does not
// exist), then RRset deletes (class ANY), value deletes (class NONE) and
// adds, for every type.
func (s *Server) handleUpdate(msg []byte, h dnsmessage.Header, qs []dnsmessage.Question, p *dnsmessage.Parser) []byte {
	if !s.verifyTSIG(msg) {
		s.mu.Lock()
		s.count("rfc2136.badsig")
		s.mu.Unlock()
		return reply(h, qs, 9, nil) // NOTAUTH
	}
	zone := norm(qs[0].Name.String())
	if !slices.Contains(s.Zones, zone) {
		return reply(h, qs, 10, nil) // NOTZONE
	}
	inZone := func(n string) bool { return n == zone || strings.HasSuffix(n, "."+zone) }
	type pre struct {
		kind   int // 0 exact, 1 must not exist, 2 must exist
		values []string
	}
	pres := map[mkey]*pre{}
	for {
		ah, err := p.AnswerHeader()
		if err != nil {
			break
		}
		k := mkey{norm(ah.Name.String()), acmedns.TypeName(ah.Type)}
		switch {
		case ah.Class == 254 && ah.Length == 0:
			pres[k] = &pre{kind: 1}
			_ = p.SkipAnswer()
		case ah.Class == 255 && ah.Length == 0:
			pres[k] = &pre{kind: 2}
			_ = p.SkipAnswer()
		default:
			_, v, err := acmedns.ParseRecord(p, ah)
			if err != nil {
				return reply(h, qs, dnsmessage.RCodeFormatError, nil)
			}
			if pres[k] == nil {
				pres[k] = &pre{}
			}
			pres[k].values = append(pres[k].values, v)
		}
	}
	type op struct {
		kind      int // 0 add, 1 delete value, 2 delete set
		name, typ string
		value     string
		ttl       int
		allAtName bool
	}
	var ops []op
	for {
		ah, err := p.AuthorityHeader()
		if err != nil {
			break
		}
		n := norm(ah.Name.String())
		if !inZone(n) {
			return reply(h, qs, 10, nil)
		}
		typ := acmedns.TypeName(ah.Type)
		switch {
		case ah.Class == 255 && ah.Length == 0:
			_ = p.SkipAuthority()
			ops = append(ops, op{kind: 2, name: n, typ: typ, allAtName: ah.Type == 255})
		default:
			_, v, err := acmedns.ParseRecord(p, ah)
			if err != nil {
				return reply(h, qs, dnsmessage.RCodeFormatError, nil)
			}
			kind := 0
			if ah.Class == 254 {
				kind = 1
			}
			ops = append(ops, op{kind: kind, name: n, typ: typ, value: v, ttl: int(ah.TTL)})
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An empty update only checks the key and zone (provider test).
	if (len(ops) > 0 || len(pres) > 0) && !s.writeHook() {
		return reply(h, qs, dnsmessage.RCodeRefused, nil)
	}
	for k, pr := range pres {
		have := sortedValues(s.list(k.name, k.typ))
		switch pr.kind {
		case 1:
			if len(have) > 0 {
				return reply(h, qs, 7, nil) // YXRRSET
			}
		case 2:
			if len(have) == 0 {
				return reply(h, qs, 8, nil) // NXRRSET
			}
		default:
			want := slices.Clone(pr.values)
			slices.Sort(want)
			if !slices.Equal(have, slices.Compact(want)) {
				return reply(h, qs, 8, nil)
			}
		}
	}
	s.count("rfc2136.update")
	for _, o := range ops {
		switch o.kind {
		case 2:
			if o.allAtName {
				for _, k := range s.keys(zone) {
					if k.name == o.name {
						s.delSet(k.name, k.typ)
					}
				}
				continue
			}
			s.delSet(o.name, o.typ)
		case 1:
			s.removeValue(o.name, o.typ, o.value)
		default:
			s.addRec(o.name, o.typ, o.value, o.ttl)
		}
	}
	return reply(h, qs, dnsmessage.RCodeSuccess, nil)
}
