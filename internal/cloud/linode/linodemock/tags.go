package linodemock

import (
	"net/http"
	"sort"
	"strings"
)

// Tags (card B8): the real API keeps every tag in an account registry.
// Giving an object a tag creates it; deleting the last object carrying it
// does not delete it (a tagged probe firewall left eridian-check behind on
// a real account). GET /v4/tags/{label} lists the live objects carrying
// it; DELETE /v4/tags/{label} removes it from them and from the registry.

// noteTags records tags in the registry (caller holds Mu).
func (s *Server) noteTags(tags []string) {
	if s.Tags == nil {
		s.Tags = map[string]bool{}
	}
	for _, t := range tags {
		s.Tags[t] = true
	}
}

// TagLabels returns the registry, sorted.
func (s *Server) TagLabels() []string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	out := make([]string, 0, len(s.Tags))
	for t := range s.Tags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// TaggedObject is one entry of GET /v4/tags/{label}.
type TaggedObject struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

func (s *Server) getTag(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	label := a[0]
	if !s.Tags[label] {
		s.Mu.Unlock()
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	var out []TaggedObject
	ids := make([]int, 0, len(s.Linodes))
	for id := range s.Linodes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		if l := s.Linodes[id]; !l.Deleted && contains(l.Tags, label) {
			out = append(out, TaggedObject{Type: "linode", Data: s.view(l)})
		}
	}
	fids := make([]int, 0, len(s.Firewalls))
	for id := range s.Firewalls {
		fids = append(fids, id)
	}
	sort.Ints(fids)
	for _, id := range fids {
		if f := s.Firewalls[id]; !f.Deleted && contains(f.Tags, label) {
			out = append(out, TaggedObject{Type: "firewall", Data: *f})
		}
	}
	s.Mu.Unlock()
	paged(w, r, out)
}

func (s *Server) deleteTag(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	label := a[0]
	if !s.Tags[label] {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	delete(s.Tags, label)
	drop := func(tags []string) []string {
		out := tags[:0:0]
		for _, t := range tags {
			if !strings.EqualFold(t, label) {
				out = append(out, t)
			}
		}
		return out
	}
	for _, l := range s.Linodes {
		l.Tags = drop(l.Tags)
	}
	for _, f := range s.Firewalls {
		f.Tags = drop(f.Tags)
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}
