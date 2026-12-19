// Package mcpguide is Eridian's built-in feature and configuration guide:
// an embedded, searchable catalog of topics (service purpose,
// architecture, features, workflows, examples, troubleshooting) and of
// every configuration key (valid values, defaults, units, precedence,
// scope, interactions, restart behavior, availability).
//
// It backs the MCP eridian_help tool and the guide's MCP resources
// (see Help, Resources and ReadResource). Everything here is static data
// compiled into the binary: the guide never contacts the controller,
// never reads files referenced by a configuration (key files, password
// files, credentials) and never returns secret values. Effective reports
// an operator's configuration document against the catalog, separating
// built-in defaults from the values the process would actually run with.
//
// Facts are taken from the production source (internal/config, api/v1,
// internal/cli, packaging) and the operator documentation (docs/); each
// topic and key names the files it was checked against, and the package
// tests verify the catalog covers every configuration field.
package mcpguide

import (
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
)

// Category groups topics.
type Category string

// Topic categories, in display order.
const (
	CategoryOverview        Category = "overview"
	CategoryArchitecture    Category = "architecture"
	CategoryFeature         Category = "feature"
	CategoryWorkflow        Category = "workflow"
	CategoryConfiguration   Category = "configuration"
	CategoryTroubleshooting Category = "troubleshooting"
)

// Categories lists the topic categories in display order.
func Categories() []Category {
	return []Category{CategoryOverview, CategoryArchitecture, CategoryFeature, CategoryWorkflow, CategoryConfiguration, CategoryTroubleshooting}
}

// Valid reports whether c is a known category.
func (c Category) Valid() bool {
	for _, k := range Categories() {
		if c == k {
			return true
		}
	}
	return false
}

// Topic is one guide page. Body is Markdown.
type Topic struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Category Category `json:"category"`
	Summary  string   `json:"summary"`
	Keywords []string `json:"keywords,omitempty"`
	// Related are other topic IDs or configuration keys.
	Related []string `json:"related,omitempty"`
	// Sources are repository paths (source or docs) the topic was
	// verified against.
	Sources []string `json:"sources,omitempty"`
	Body    string   `json:"body"`
}

// Guide is an immutable catalog of topics and configuration keys.
type Guide struct {
	topics  []Topic
	byTopic map[string]int
	keys    []ConfigKey
	byKey   map[string]int
	index   []doc // search index
}

//go:embed topics/*.md
var topicFS embed.FS

var defaultGuide *Guide

func init() {
	g, err := New(nil)
	if err != nil {
		panic("mcpguide: built-in catalog invalid: " + err.Error())
	}
	defaultGuide = g
}

// Default returns the built-in guide.
func Default() *Guide { return defaultGuide }

var topicIDRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// New builds a guide from the embedded topics and configuration keys plus
// extra topics (for example tool pages registered by the MCP server). It
// validates the whole catalog: unique IDs, known categories, non-empty
// titles, summaries and bodies, and related references that resolve.
func New(extra []Topic) (*Guide, error) {
	topics, err := loadTopics(topicFS)
	if err != nil {
		return nil, err
	}
	topics = append(topics, extra...)
	g := &Guide{byTopic: map[string]int{}, byKey: map[string]int{}}
	keys := configKeys()
	for i, k := range keys {
		if _, dup := g.byKey[k.Key]; dup {
			return nil, fmt.Errorf("duplicate configuration key %q", k.Key)
		}
		if err := k.check(); err != nil {
			return nil, fmt.Errorf("configuration key %q: %w", k.Key, err)
		}
		g.byKey[k.Key] = i
	}
	g.keys = keys
	sort.SliceStable(topics, func(i, j int) bool {
		ci, cj := categoryRank(topics[i].Category), categoryRank(topics[j].Category)
		if ci != cj {
			return ci < cj
		}
		return topics[i].ID < topics[j].ID
	})
	for i, t := range topics {
		switch {
		case !topicIDRe.MatchString(t.ID):
			return nil, fmt.Errorf("topic %q: id must be lowercase words joined by '-'", t.ID)
		case !t.Category.Valid():
			return nil, fmt.Errorf("topic %q: unknown category %q", t.ID, t.Category)
		case strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Summary) == "" || strings.TrimSpace(t.Body) == "":
			return nil, fmt.Errorf("topic %q: title, summary and body are required", t.ID)
		}
		if _, dup := g.byTopic[t.ID]; dup {
			return nil, fmt.Errorf("duplicate topic %q", t.ID)
		}
		if _, clash := g.byKey[t.ID]; clash {
			return nil, fmt.Errorf("topic %q has the name of a configuration key", t.ID)
		}
		g.byTopic[t.ID] = i
	}
	g.topics = topics
	for _, t := range topics {
		for _, r := range t.Related {
			if !g.known(r) {
				return nil, fmt.Errorf("topic %q: related %q is neither a topic nor a configuration key", t.ID, r)
			}
		}
	}
	for _, k := range keys {
		for _, r := range append(append([]string{}, k.Related...), k.OverriddenBy...) {
			if !g.known(r) {
				return nil, fmt.Errorf("configuration key %q: related %q is neither a topic nor a configuration key", k.Key, r)
			}
		}
	}
	g.buildIndex()
	return g, nil
}

func (g *Guide) known(ref string) bool {
	_, t := g.byTopic[ref]
	_, k := g.byKey[ref]
	return t || k
}

func categoryRank(c Category) int {
	for i, k := range Categories() {
		if c == k {
			return i
		}
	}
	return len(Categories())
}

// Topics returns every topic (copies), by category then ID; category ""
// means all.
func (g *Guide) Topics(c Category) []Topic {
	var out []Topic
	for _, t := range g.topics {
		if c == "" || t.Category == c {
			out = append(out, t.clone())
		}
	}
	return out
}

// Topic returns the topic with id.
func (g *Guide) Topic(id string) (Topic, bool) {
	i, ok := g.byTopic[strings.ToLower(strings.TrimSpace(id))]
	if !ok {
		return Topic{}, false
	}
	return g.topics[i].clone(), true
}

// ConfigKeys returns the configuration keys (copies) in catalog order;
// scope "" means all.
func (g *Guide) ConfigKeys(s Scope) []ConfigKey {
	var out []ConfigKey
	for _, k := range g.keys {
		if s == "" || k.Scope == s {
			out = append(out, k.clone())
		}
	}
	return out
}

// ConfigKey returns the key named key. Array indexes are accepted and
// normalized ("agent.roots[2].path" finds "agent.roots[].path").
func (g *Guide) ConfigKey(key string) (ConfigKey, bool) {
	i, ok := g.byKey[NormalizeKey(key)]
	if !ok {
		return ConfigKey{}, false
	}
	return g.keys[i].clone(), true
}

var indexRe = regexp.MustCompile(`\[\d*\]`)

// NormalizeKey trims key and rewrites array indexes ("[3]") to "[]", the
// form the catalog uses. Environment variable and flag keys keep their
// case; configuration paths are lowercased.
func NormalizeKey(key string) string {
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "env.") || strings.HasPrefix(key, "flag.") {
		return key
	}
	return indexRe.ReplaceAllString(strings.ToLower(key), "[]")
}

func (t Topic) clone() Topic {
	t.Keywords = append([]string(nil), t.Keywords...)
	t.Related = append([]string(nil), t.Related...)
	t.Sources = append([]string(nil), t.Sources...)
	return t
}

// loadTopics parses every topics/*.md file. A file starts with a header
// block between "---" lines of "name: value" pairs (id, title, category,
// summary, keywords, related, sources; lists comma-separated), followed
// by the Markdown body.
func loadTopics(fsys fs.FS) ([]Topic, error) {
	names, err := fs.Glob(fsys, "topics/*.md")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []Topic
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		t, err := parseTopic(string(b))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		if want := strings.TrimSuffix(strings.TrimPrefix(n, "topics/"), ".md"); t.ID != want {
			return nil, fmt.Errorf("%s: id %q must match the file name", n, t.ID)
		}
		out = append(out, t)
	}
	return out, nil
}

func parseTopic(s string) (Topic, error) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return Topic{}, fmt.Errorf("missing header")
	}
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return Topic{}, fmt.Errorf("unterminated header")
	}
	var t Topic
	list := func(v string) []string {
		var out []string
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return Topic{}, fmt.Errorf("header line %q: want name: value", line)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		switch strings.TrimSpace(k) {
		case "id":
			t.ID = v
		case "title":
			t.Title = v
		case "category":
			t.Category = Category(v)
		case "summary":
			t.Summary = v
		case "keywords":
			t.Keywords = list(v)
		case "related":
			t.Related = list(v)
		case "sources":
			t.Sources = list(v)
		default:
			return Topic{}, fmt.Errorf("unknown header %q", k)
		}
	}
	t.Body = strings.TrimSpace(body) + "\n"
	return t, nil
}
