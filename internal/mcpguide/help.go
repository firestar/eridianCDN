package mcpguide

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrNotFound reports an unknown topic, key or resource.
var ErrNotFound = errors.New("not found")

// HelpRequest is the eridian_help tool input. Exactly one of Topic, Key
// and Query is normally set; none returns the index. Topic also accepts a
// configuration key.
type HelpRequest struct {
	Topic    string `json:"topic,omitempty"`
	Key      string `json:"key,omitempty"`
	Query    string `json:"query,omitempty"`
	Kind     string `json:"kind,omitempty"`     // search filter: topic or config
	Category string `json:"category,omitempty"` // index and search filter
	Scope    string `json:"scope,omitempty"`    // search filter for configuration keys
	Limit    int    `json:"limit,omitempty"`
}

// Help answer kinds.
const (
	HelpIndex  = "index"
	HelpTopic  = "topic"
	HelpConfig = "config"
	HelpSearch = "search"
)

// TopicRef is a topic listed in an index.
type TopicRef struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Category Category `json:"category"`
	Summary  string   `json:"summary"`
	URI      string   `json:"uri"`
}

// HelpResponse is the eridian_help tool output: Markdown for display plus
// the structured value.
type HelpResponse struct {
	Kind        string     `json:"kind"`
	Markdown    string     `json:"markdown"`
	Topic       *Topic     `json:"topic,omitempty"`
	Key         *ConfigKey `json:"key,omitempty"`
	Search      *Results   `json:"search,omitempty"`
	Index       []TopicRef `json:"index,omitempty"`
	Suggestions []Hit      `json:"suggestions,omitempty"`
}

// Help answers a eridian_help request. An unknown topic or key returns
// ErrNotFound together with a response carrying search suggestions.
func (g *Guide) Help(req HelpRequest) (HelpResponse, error) {
	cat, scope := Category(strings.TrimSpace(req.Category)), Scope(strings.TrimSpace(req.Scope))
	if cat != "" && !cat.Valid() {
		return HelpResponse{}, fmt.Errorf("%w: unknown category %q (want %s)", ErrInvalid, cat, joinCats())
	}
	if scope != "" && !scope.Valid() {
		return HelpResponse{}, fmt.Errorf("%w: unknown scope %q (want %s)", ErrInvalid, scope, joinScopes())
	}
	id, key, q := strings.TrimSpace(req.Topic), strings.TrimSpace(req.Key), strings.TrimSpace(req.Query)
	switch {
	case id != "":
		if t, ok := g.Topic(id); ok {
			return HelpResponse{Kind: HelpTopic, Topic: &t, Markdown: g.RenderTopic(t)}, nil
		}
		if k, ok := g.ConfigKey(id); ok {
			return HelpResponse{Kind: HelpConfig, Key: &k, Markdown: g.RenderKey(k)}, nil
		}
		return g.notFound("topic", id)
	case key != "":
		if k, ok := g.ConfigKey(key); ok {
			return HelpResponse{Kind: HelpConfig, Key: &k, Markdown: g.RenderKey(k)}, nil
		}
		return g.notFound("configuration key", key)
	case q != "":
		r, err := g.Search(q, SearchOptions{Kind: req.Kind, Category: cat, Scope: scope, Limit: req.Limit})
		if err != nil {
			return HelpResponse{}, err
		}
		return HelpResponse{Kind: HelpSearch, Search: &r, Markdown: renderResults(r)}, nil
	}
	idx := g.topicRefs(cat)
	return HelpResponse{Kind: HelpIndex, Index: idx, Markdown: g.renderIndex(idx)}, nil
}

func (g *Guide) notFound(what, name string) (HelpResponse, error) {
	r, _ := g.Search(name, SearchOptions{Limit: 5})
	resp := HelpResponse{Kind: HelpSearch, Search: &r, Suggestions: r.Hits,
		Markdown: fmt.Sprintf("No %s %q.\n\n", what, name) + renderResults(r)}
	return resp, fmt.Errorf("%w: %s %q", ErrNotFound, what, name)
}

func (g *Guide) topicRefs(c Category) []TopicRef {
	var out []TopicRef
	for _, t := range g.topics {
		if c == "" || t.Category == c {
			out = append(out, TopicRef{ID: t.ID, Title: t.Title, Category: t.Category, Summary: t.Summary, URI: TopicURI(t.ID)})
		}
	}
	return out
}

func joinCats() string {
	var s []string
	for _, c := range Categories() {
		s = append(s, string(c))
	}
	return strings.Join(s, ", ")
}

func joinScopes() string {
	var s []string
	for _, c := range Scopes() {
		s = append(s, string(c))
	}
	return strings.Join(s, ", ")
}

// RenderTopic renders a topic as Markdown.
func (g *Guide) RenderTopic(t Topic) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n\n%s", t.Title, t.Summary, t.Body)
	if len(t.Related) > 0 {
		b.WriteString("\nRelated: ")
		for i, r := range t.Related {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "`%s`", r)
		}
		b.WriteString("\n")
	}
	if len(t.Sources) > 0 {
		fmt.Fprintf(&b, "\nVerified against: %s\n", strings.Join(t.Sources, ", "))
	}
	return b.String()
}

// RenderKey renders a configuration key as Markdown.
func (g *Guide) RenderKey(k ConfigKey) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# `%s`\n\n%s\n\n", k.Key, k.Summary)
	line := func(name, v string) {
		if v != "" {
			fmt.Fprintf(&b, "- **%s:** %s\n", name, v)
		}
	}
	line("Scope", scopeText(k.Scope))
	line("Type", k.Type)
	if len(k.Enum) > 0 {
		line("Allowed", "`"+strings.Join(k.Enum, "`, `")+"`")
	}
	line("Valid values", k.Values)
	if k.Default != "" {
		line("Default", "`"+k.Default+"`")
	} else {
		line("Default", "none")
	}
	line("Default notes", k.DefaultNote)
	line("Unit", k.Unit)
	line("Required", k.Required)
	if len(k.Roles) > 0 {
		var rs []string
		for _, r := range k.Roles {
			rs = append(rs, string(r))
		}
		line("Roles", strings.Join(rs, ", "))
	}
	line("Precedence", k.Precedence)
	if len(k.OverriddenBy) > 0 {
		line("Overridden by", "`"+strings.Join(k.OverriddenBy, "`, `")+"`")
	}
	line("Interactions", k.Interactions)
	line("Takes effect", applyText(k.Apply))
	line("Apply notes", k.ApplyNote)
	line("Availability", k.Availability)
	if k.SecretRef {
		line("Secret", "names or is secret material; Eridian never returns its content and this guide never shows its value")
	}
	if k.Example != "" {
		line("Example", "`"+k.Example+"`")
	}
	if len(k.Related) > 0 {
		line("Related", "`"+strings.Join(k.Related, "`, `")+"`")
	}
	line("Verified against", strings.Join(k.Sources, ", "))
	return b.String()
}

func scopeText(s Scope) string {
	switch s {
	case ScopeFile:
		return "configuration file (eridian.json, per host)"
	case ScopeCluster:
		return "cluster-wide setting stored by the controller"
	case ScopeGroupNode:
		return "per server group or per server, stored by the controller"
	case ScopeEnv:
		return "environment variable"
	case ScopeInstaller:
		return "Linux package installer environment variable"
	case ScopeFlag:
		return "command-line flag"
	}
	return string(s)
}

func applyText(a Apply) string {
	switch a {
	case ApplyRestart:
		return "after a service restart"
	case ApplyLive:
		return "live on running nodes (next cluster snapshot), no restart"
	case ApplyReload:
		return "file content reloaded automatically; changing the key needs a restart"
	case ApplyPerUse:
		return "file read on each use; changing the key needs a restart"
	case ApplyInstall:
		return "once, when the package writes the first configuration"
	case ApplyInvocation:
		return "on each command run"
	}
	return string(a)
}

func renderResults(r Results) string {
	var b strings.Builder
	if len(r.Hits) == 0 {
		fmt.Fprintf(&b, "No guide entries match %q. Try fewer or shorter words, or list topics with an empty request.\n", r.Query)
		return b.String()
	}
	if r.Partial {
		fmt.Fprintf(&b, "Nothing matches every word of %q; closest entries:\n\n", r.Query)
	} else {
		fmt.Fprintf(&b, "%d of %d entries for %q:\n\n", len(r.Hits), r.Total, r.Query)
	}
	for _, h := range r.Hits {
		if h.Kind == KindConfig {
			fmt.Fprintf(&b, "- config `%s` — %s (%s)\n", h.ID, h.Summary, h.URI)
		} else {
			fmt.Fprintf(&b, "- topic `%s`: %s — %s (%s)\n", h.ID, h.Title, h.Summary, h.URI)
		}
	}
	return b.String()
}

func (g *Guide) renderIndex(idx []TopicRef) string {
	var b strings.Builder
	b.WriteString("# Eridian guide\n\nAsk for a topic by ID, a configuration key, or search with a query.\n")
	var last Category
	for _, t := range idx {
		if t.Category != last {
			fmt.Fprintf(&b, "\n## %s\n\n", strings.ToUpper(string(t.Category[:1]))+string(t.Category[1:]))
			last = t.Category
		}
		fmt.Fprintf(&b, "- `%s`: %s — %s\n", t.ID, t.Title, t.Summary)
	}
	fmt.Fprintf(&b, "\nConfiguration keys: %d documented (%s).\n", len(g.keys), ConfigIndexURI)
	return b.String()
}

// Resource URIs.
const (
	URIPrefix      = "eridian://guide/"
	IndexURI       = URIPrefix + "index"
	ConfigIndexURI = URIPrefix + "config"
	topicPrefix    = URIPrefix + "topics/"
	configPrefix   = URIPrefix + "config/"
	MIMEMarkdown   = "text/markdown"
)

// TopicURI is the resource URI of topic id.
func TopicURI(id string) string { return topicPrefix + id }

// ConfigURI is the resource URI of configuration key k.
func ConfigURI(k string) string { return configPrefix + url.PathEscape(k) }

// Resource describes one readable guide resource (MCP resources/list).
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
}

// ResourceTemplate describes a family of resources (MCP
// resources/templates/list).
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
}

// ResourceContent is a read resource (MCP resources/read).
type ResourceContent struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType"`
	Text     string `json:"text"`
}

// Resources lists the guide index, the configuration index, every topic
// and every configuration key.
func (g *Guide) Resources() []Resource {
	out := []Resource{
		{URI: IndexURI, Name: "guide-index", Title: "Eridian guide", Description: "Topics by category.", MIMEType: MIMEMarkdown},
		{URI: ConfigIndexURI, Name: "config-index", Title: "Eridian configuration keys", Description: "Every setting by scope with defaults.", MIMEType: MIMEMarkdown},
	}
	for _, t := range g.topics {
		out = append(out, Resource{URI: TopicURI(t.ID), Name: "topic-" + t.ID, Title: t.Title, Description: t.Summary, MIMEType: MIMEMarkdown})
	}
	for _, k := range g.keys {
		out = append(out, Resource{URI: ConfigURI(k.Key), Name: "config-" + k.Key, Title: k.Key, Description: k.Summary, MIMEType: MIMEMarkdown})
	}
	return out
}

// ResourceTemplates lists the parameterized guide resources.
func (g *Guide) ResourceTemplates() []ResourceTemplate {
	return []ResourceTemplate{
		{URITemplate: topicPrefix + "{id}", Name: "guide-topic", Title: "Eridian guide topic", Description: "One guide topic by ID.", MIMEType: MIMEMarkdown},
		{URITemplate: configPrefix + "{key}", Name: "guide-config-key", Title: "Eridian configuration key", Description: "One configuration key (path-escaped), e.g. agent.transfer.concurrency.", MIMEType: MIMEMarkdown},
	}
}

// ReadResource returns the Markdown of a guide resource.
func (g *Guide) ReadResource(uri string) (ResourceContent, error) {
	text, err := g.resourceText(uri)
	if err != nil {
		return ResourceContent{}, err
	}
	return ResourceContent{URI: uri, MIMEType: MIMEMarkdown, Text: text}, nil
}

func (g *Guide) resourceText(uri string) (string, error) {
	switch {
	case uri == IndexURI:
		return g.renderIndex(g.topicRefs("")), nil
	case uri == ConfigIndexURI:
		return g.renderConfigIndex(), nil
	case strings.HasPrefix(uri, topicPrefix):
		if t, ok := g.Topic(strings.TrimPrefix(uri, topicPrefix)); ok {
			return g.RenderTopic(t), nil
		}
	case strings.HasPrefix(uri, configPrefix):
		k, err := url.PathUnescape(strings.TrimPrefix(uri, configPrefix))
		if err == nil {
			if ck, ok := g.ConfigKey(k); ok {
				return g.RenderKey(ck), nil
			}
		}
	}
	return "", fmt.Errorf("%w: resource %q", ErrNotFound, uri)
}

func (g *Guide) renderConfigIndex() string {
	var b strings.Builder
	b.WriteString("# Eridian configuration keys\n\nDefaults are built-in values used when a key is unset; `eridian config validate` checks a file, and the guide's effective report shows the values a process would run with.\n")
	for _, s := range Scopes() {
		keys := g.ConfigKeys(s)
		if len(keys) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n", scopeText(s))
		for _, k := range keys {
			def := "none"
			if k.Default != "" {
				def = "`" + k.Default + "`"
			}
			fmt.Fprintf(&b, "- `%s` (%s, default %s, %s) — %s\n", k.Key, k.Type, def, applyText(k.Apply), k.Summary)
		}
	}
	return b.String()
}
