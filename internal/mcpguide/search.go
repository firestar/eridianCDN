package mcpguide

import (
	"errors"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Hit kinds.
const (
	KindTopic  = "topic"
	KindConfig = "config"
)

// Search limits.
const (
	DefaultSearchLimit = 10
	MaxSearchLimit     = 50
	maxQueryLen        = 256
)

// ErrInvalid reports a malformed request (unknown kind, category or
// scope, overlong query).
var ErrInvalid = errors.New("invalid request")

// SearchOptions narrow a search.
type SearchOptions struct {
	Kind     string   `json:"kind,omitempty"`     // "topic", "config" or "" (both)
	Category Category `json:"category,omitempty"` // topics only
	Scope    Scope    `json:"scope,omitempty"`    // configuration keys only
	Limit    int      `json:"limit,omitempty"`    // default 10, max 50
}

// Hit is one search result.
type Hit struct {
	Kind    string  `json:"kind"`
	ID      string  `json:"id"` // topic ID or configuration key
	Title   string  `json:"title"`
	Summary string  `json:"summary"`
	Snippet string  `json:"snippet,omitempty"`
	URI     string  `json:"uri"`
	Score   float64 `json:"score"`
}

// Results is a search answer. Partial is set when no entry matched every
// query term and the hits match only some.
type Results struct {
	Query   string `json:"query"`
	Total   int    `json:"total"`
	Partial bool   `json:"partial,omitempty"`
	Hits    []Hit  `json:"hits"`
}

// Field weights.
const (
	wID       = 10
	wTitle    = 8
	wKeyword  = 6
	wSummary  = 3
	wDetail   = 2
	wBody     = 1
	exactBump = 100
)

type field struct {
	weight float64
	tokens map[string]bool
}

type doc struct {
	kind     string
	id       string
	title    string
	summary  string
	category Category
	scope    Scope
	body     string // snippet source
	fields   []field
}

func newField(w float64, texts ...string) field {
	f := field{weight: w, tokens: map[string]bool{}}
	for _, t := range texts {
		for _, tok := range tokenize(t) {
			f.tokens[tok] = true
		}
	}
	return f
}

func (g *Guide) buildIndex() {
	g.index = g.index[:0]
	for _, t := range g.topics {
		g.index = append(g.index, doc{kind: KindTopic, id: t.ID, title: t.Title, summary: t.Summary, category: t.Category, body: t.Body,
			fields: []field{
				newField(wID, t.ID),
				newField(wTitle, t.Title),
				newField(wKeyword, strings.Join(t.Keywords, " "), strings.Join(t.Related, " ")),
				newField(wSummary, t.Summary),
				newField(wBody, t.Body),
			}})
	}
	for _, k := range g.keys {
		detail := strings.Join([]string{k.Values, strings.Join(k.Enum, " "), k.Default, k.DefaultNote, k.Unit, k.Required,
			k.Precedence, strings.Join(k.OverriddenBy, " "), k.Interactions, string(k.Apply), k.ApplyNote, k.Availability,
			string(k.Scope), k.Type, k.Example}, " ")
		g.index = append(g.index, doc{kind: KindConfig, id: k.Key, title: k.Key, summary: k.Summary, scope: k.Scope, body: detail,
			fields: []field{
				newField(wID, k.Key),
				newField(wKeyword, strings.Join(k.Related, " ")),
				newField(wSummary, k.Summary),
				newField(wDetail, detail),
			}})
	}
}

// Search finds topics and configuration keys matching every term of
// query (case-insensitive; plurals and prefixes of at least three letters
// match). When nothing matches every term, entries matching some terms
// are returned with Partial set. An exact topic ID or key ranks first.
func (g *Guide) Search(query string, opt SearchOptions) (Results, error) {
	res := Results{Query: query, Hits: []Hit{}}
	switch {
	case len(query) > maxQueryLen:
		return res, errors.Join(ErrInvalid, errors.New("query longer than 256 bytes"))
	case opt.Kind != "" && opt.Kind != KindTopic && opt.Kind != KindConfig:
		return res, errors.Join(ErrInvalid, errors.New(`kind must be "topic" or "config"`))
	case opt.Category != "" && !opt.Category.Valid():
		return res, errors.Join(ErrInvalid, errors.New("unknown category"))
	case opt.Scope != "" && !opt.Scope.Valid():
		return res, errors.Join(ErrInvalid, errors.New("unknown scope"))
	}
	limit := opt.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	limit = min(limit, MaxSearchLimit)
	terms := uniq(tokenize(query))
	if len(terms) == 0 {
		return res, nil
	}
	exact := strings.TrimSpace(query)
	normExact := NormalizeKey(exact)
	type scored struct {
		d       *doc
		score   float64
		matched int
	}
	var all []scored
	for i := range g.index {
		d := &g.index[i]
		switch {
		case opt.Kind != "" && d.kind != opt.Kind,
			opt.Category != "" && (d.kind != KindTopic || d.category != opt.Category),
			opt.Scope != "" && (d.kind != KindConfig || d.scope != opt.Scope):
			continue
		}
		var s float64
		matched := 0
		for _, t := range terms {
			best := 0.0
			for _, f := range d.fields {
				if w := f.match(t); w > best {
					best = w
				}
			}
			if best > 0 {
				matched++
				s += best
			}
		}
		if matched == 0 {
			continue
		}
		// Exact names win; environment variables and flags also match
		// without their "env." / "flag." prefix.
		if d.id == normExact || strings.EqualFold(d.id, exact) || d.id == "env."+exact || d.id == "flag."+exact {
			s += exactBump
		}
		all = append(all, scored{d, s, matched})
	}
	full := all[:0:0]
	for _, x := range all {
		if x.matched == len(terms) {
			full = append(full, x)
		}
	}
	if len(full) == 0 && len(all) > 0 {
		res.Partial = true
		full = all
	}
	sort.SliceStable(full, func(i, j int) bool {
		a, b := full[i], full[j]
		if a.matched != b.matched {
			return a.matched > b.matched
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if a.d.kind != b.d.kind {
			return a.d.kind == KindTopic
		}
		// Shallower keys first ("transport.concurrency" before the ST2
		// "settings.cloud.concurrency"), then by name.
		if da, db := strings.Count(a.d.id, "."), strings.Count(b.d.id, "."); da != db {
			return da < db
		}
		return a.d.id < b.d.id
	})
	res.Total = len(full)
	for _, x := range full[:min(limit, len(full))] {
		h := Hit{Kind: x.d.kind, ID: x.d.id, Title: x.d.title, Summary: x.d.summary, Score: x.score,
			Snippet: snippet(x.d.body, terms)}
		if x.d.kind == KindTopic {
			h.URI = TopicURI(x.d.id)
		} else {
			h.URI = ConfigURI(x.d.id)
		}
		res.Hits = append(res.Hits, h)
	}
	return res, nil
}

// match returns the field's weight for term t: full for an exact token,
// half for a token t is a prefix of (t at least three characters).
func (f field) match(t string) float64 {
	if f.tokens[t] {
		return f.weight
	}
	if len(t) < 3 {
		return 0
	}
	for tok := range f.tokens {
		if strings.HasPrefix(tok, t) {
			return f.weight / 2
		}
	}
	return 0
}

// tokenize lowercases s and splits it into words. Compound tokens such as
// "agent.transfer.concurrency", "ERIDIAN_CONFIG" or "--role" are kept
// whole and also split into their parts. Words are stemmed lightly
// (plural endings).
func tokenize(s string) []string {
	var out []string
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	isJoin := func(r rune) bool { return r == '.' || r == '_' || r == '-' || r == '[' || r == ']' || r == '/' }
	for _, raw := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !isWord(r) && !isJoin(r) }) {
		whole := strings.TrimFunc(raw, func(r rune) bool { return !isWord(r) })
		if whole == "" {
			continue
		}
		parts := strings.FieldsFunc(whole, func(r rune) bool { return !isWord(r) })
		if len(parts) > 1 {
			out = append(out, whole, NormalizeKey(whole))
		}
		for _, p := range parts {
			out = append(out, stem(p))
		}
	}
	return out
}

func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us"):
		return w[:len(w)-1]
	}
	return w
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// snippet returns the first non-heading line of body containing a query
// term, trimmed to about 200 characters.
func snippet(body string, terms []string) string {
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		lt := map[string]bool{}
		for _, t := range tokenize(l) {
			lt[t] = true
		}
		for _, t := range terms {
			hit := lt[t]
			if !hit && len(t) >= 3 {
				for tok := range lt {
					if strings.HasPrefix(tok, t) {
						hit = true
						break
					}
				}
			}
			if hit {
				return truncate(l, 200)
			}
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}
