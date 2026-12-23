package publish

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Path rules (package F, contract section 11).

const pathRulesBuilt = true

// compiledRule is one path rule. Rules compare r.URL.Path, the decoded
// path, so another encoding of the same path does not avoid them.
type compiledRule struct {
	index    int // in the service's rules
	name     string
	match    apiv1.PathMatch
	redirect *ruleRedirect // nil: none
	bypass   bool          // cache mode bypass
	ttl      time.Duration // cache mode ttl; 0: not set
	// headers are the rule's header changes (nil: none), for the headers
	// step, which applies them after the service's own (section 7.1).
	// Validated, names canonical, never changed.
	headers *apiv1.HeaderEdits
}

type ruleRedirect struct {
	to        string
	status    int
	prefix    string // the matched prefix, for keepRest
	keepRest  bool
	keepQuery bool
}

func compileRules(sv *apiv1.NodeService) ([]compiledRule, error) {
	if err := apiv1.ValidatePathRules(sv.Rules, sv.PathPrefix, sv.Cache); err != nil {
		return nil, err
	}
	return compileRuleList(sv.Rules)
}

// compileRuleList compiles valid rules.
func compileRuleList(rules []apiv1.PathRule) ([]compiledRule, error) {
	var out []compiledRule
	for i, r := range rules {
		c := compiledRule{index: i, name: r.Name, match: r.Match, headers: r.Headers}
		if r.Cache != nil {
			c.bypass = r.Cache.Mode == apiv1.PathCacheBypass
			c.ttl = secs(r.Cache.TTLSeconds)
		}
		if d := r.Redirect; d != nil {
			u, err := url.Parse(d.To)
			if err != nil {
				return nil, err
			}
			c.redirect = &ruleRedirect{to: d.To, status: d.Status, prefix: r.Match.Path, keepRest: d.KeepRest, keepQuery: d.KeepQuery}
			if d.KeepRest && u.Path == "" {
				// The rest must never continue the host name.
				c.redirect.to += "/"
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// matchRule is the first rule that matches the decoded request path (nil:
// none).
func matchRule(rules []compiledRule, path string) *compiledRule {
	for i := range rules {
		m, ok := &rules[i].match, false
		switch m.Kind {
		case apiv1.PathMatchPrefix:
			ok = strings.HasPrefix(path, m.Path)
		case apiv1.PathMatchSuffix:
			ok = strings.HasSuffix(path, m.Path)
		case apiv1.PathMatchExact:
			ok = path == m.Path
		}
		if ok {
			return &rules[i]
		}
	}
	return nil
}

// location is the redirect's target for a request with this decoded path
// and raw query. ok is false when the path is none that could be served
// ("..", empty segments, "\", control characters): it is not carried into a
// Location. Host and scheme come only from the setting.
func (d *ruleRedirect) location(path, query string) (loc string, ok bool) {
	loc = d.to
	if d.keepRest {
		rest := strings.TrimLeft(path[len(d.prefix):], "/")
		if apiv1.ValidateProxyPath(strings.TrimSuffix(rest, "/")) != nil {
			return "", false
		}
		loc += uriEncode(rest, true)
	}
	if strings.HasPrefix(loc, "//") || strings.HasPrefix(loc, `/\`) {
		return "", false // would name another host
	}
	if d.keepQuery {
		if q := keptQuery(query); q != "" {
			sep := "?"
			if strings.Contains(loc, "?") {
				sep = "&"
			}
			loc += sep + q
		}
	}
	return loc, true
}

// signaturePrefix starts the names of the query parameters that belong to
// the edge (contract section 9.2).
const signaturePrefix = "eri_"

// keptQuery is raw without the edge's own parameters, safe to put into a
// header.
func keptQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := slices.DeleteFunc(strings.Split(raw, "&"), func(part string) bool {
		name, _, _ := strings.Cut(part, "=")
		name, err := url.QueryUnescape(name)
		return err != nil || strings.HasPrefix(name, signaturePrefix)
	})
	var b strings.Builder
	for _, c := range []byte(strings.Join(parts, "&")) {
		if c <= ' ' || c >= 0x7f || strings.IndexByte("\"<>\\#", c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// applyRule is step 16: it sets st.rule and answers redirects.
func (e *Edge) applyRule(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	st.rule = matchRule(st.rt.rules.rules, r.URL.Path)
	if st.rule == nil || st.rule.redirect == nil {
		return false
	}
	loc, ok := st.rule.redirect.location(r.URL.Path, st.query)
	if !ok {
		notFound(w) // as for content
		return true
	}
	// Not http.Redirect: it would clean the target's path.
	h := w.Header()
	h.Set("Location", loc)
	// Short, so that a wrong permanent redirect can be corrected.
	h.Set("Cache-Control", "max-age=300")
	if st.rt.svc.SignedURLs != nil {
		h.Set("Cache-Control", "no-store")
	}
	w.WriteHeader(st.rule.redirect.status)
	return true
}

// bypassCache reports a matched rule with cache mode bypass: neither read
// nor store.
func (st *reqState) bypassCache() bool { return st.rule != nil && st.rule.bypass }

// ruleFreshness is freshness under the matched rule (nil: none); it decides
// what a fill or revalidation stores. A rule's ttl replaces what the origin
// says about the time, not its no-store or private.
func ruleFreshness(rule *compiledRule, pol *apiv1.CachePolicy, h http.Header, now time.Time) (time.Duration, bool) {
	if rule != nil && rule.ttl > 0 {
		p := *pol
		p.OverrideOrigin, p.DefaultTTLSeconds = true, int(rule.ttl/time.Second)
		pol = &p
	}
	return freshness(pol, h, now)
}

// ---- controller ----

// checkRuleLoops refuses redirects that lead back to a rule already used.
func checkRuleLoops(_ *store.ReadTx, sv *apiv1.Service) error {
	if !slices.ContainsFunc(sv.Rules, func(r apiv1.PathRule) bool { return r.Redirect != nil }) {
		return nil
	}
	rules, err := compileRuleList(sv.Rules)
	if err != nil {
		return err
	}
	t := ruleTracer{rules: rules, prefix: sv.PathPrefix, domains: sv.Domains}
	for i := range rules {
		if rules[i].redirect != nil && t.loops(&rules[i]) {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "the redirect of rule %q leads back to a rule already used, so it would never end", rules[i].name).
				WithField(fmt.Sprintf("rules[%d].redirect.to", i)).WithDetail("reason", "redirect_loop")
		}
	}
	return nil
}

// ruleTracer follows redirects through the rules of one service.
type ruleTracer struct {
	rules   []compiledRule
	prefix  string
	domains []string
}

// own is the decoded path a client asks this service for after a redirect
// to loc; ok is false when loc leads elsewhere.
func (t *ruleTracer) own(loc string) (path string, ok bool) {
	u, err := url.Parse(loc)
	if err != nil || u.Host != "" && !slices.Contains(t.domains, apiv1.NormalizeDomain(u.Hostname())) {
		return "", false
	}
	// Clients resolve dot segments before they ask.
	path = (&url.URL{Path: "/"}).ResolveReference(&url.URL{Path: u.Path}).Path
	if path == "" {
		path = "/"
	}
	if path+"/" == t.prefix {
		path = t.prefix // the edge adds the slash
	}
	return path, strings.HasPrefix(path, t.prefix)
}

func (t *ruleTracer) loops(rule *compiledRule) bool {
	d := rule.redirect
	if !d.keepRest {
		return t.follow(rule, "", d.to, true)
	}
	to, own := t.own(d.to)
	if own && strings.HasPrefix(to, d.prefix) {
		return true // every round makes the path longer
	}
	// The rest may be anything. Try none, and those that lead into the other
	// rules.
	rests := []string{""}
	for i := range t.rules {
		m := t.rules[i].match
		if m.Kind == apiv1.PathMatchSuffix {
			rests = append(rests, "x"+m.Path)
		} else if rest, ok := strings.CutPrefix(m.Path, to); own && ok {
			rests = append(rests, rest)
		}
	}
	for _, rest := range rests {
		start := d.prefix + rest
		if matchRule(t.rules, start) != rule {
			continue // an earlier rule answers this path
		}
		// Coming by a rule twice may be fine when the path gets shorter, so
		// for the guessed paths only the same path again counts.
		if loc, ok := d.location(start, ""); ok && t.follow(rule, start, loc, rest == "") {
			return true
		}
	}
	return false
}

// follow reports whether the redirect of rule for path start to loc ends in
// a loop: at a path seen before, or with strict at a rule already used.
func (t *ruleTracer) follow(rule *compiledRule, start, loc string, strict bool) bool {
	used, seen := map[*compiledRule]bool{rule: true}, map[string]bool{start: true}
	for range t.rules {
		path, ok := t.own(loc)
		if !ok {
			return false
		}
		if rule = matchRule(t.rules, path); rule == nil || rule.redirect == nil {
			return false
		}
		if seen[path] || strict && used[rule] {
			return true
		}
		used[rule], seen[path] = true, true
		if loc, ok = rule.redirect.location(path, ""); !ok {
			return false
		}
	}
	return false
}

func previewRules(in *previewInput) ([]apiv1.ValidationProblem, error) {
	var out []apiv1.ValidationProblem
	for i, r := range in.next.Rules {
		field := fmt.Sprintf("rules[%d]", i)
		if d := r.Redirect; d != nil && d.KeepRest && strings.HasSuffix(r.Match.Path, "/") && !strings.HasSuffix(d.To, "/") {
			if u, err := url.Parse(d.To); err == nil && u.Path != "" {
				out = append(out, problemf(apiv1.SeverityWarning, field+".redirect.to", "joined_path",
					"%sa.txt will be redirected to %sa.txt; end the target with / to keep a.txt a name of its own", r.Match.Path, d.To))
			}
		}
		if r.Cache == nil || r.Cache.Mode != apiv1.PathCacheTTL || in.cur == nil || in.cur.Cache == nil {
			continue
		}
		if !slices.ContainsFunc(in.cur.Rules, func(o apiv1.PathRule) bool { return o.Match == r.Match && o.Cache != nil && *o.Cache == *r.Cache }) {
			out = append(out, problemf(apiv1.SeverityWarning, field+".cache.ttl_seconds", "cached_with_old_ttl",
				"objects already cached keep their old time; purge the matching paths to apply rule %q to them now", r.Name))
		}
	}
	return out, nil
}
