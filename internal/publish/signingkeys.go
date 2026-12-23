package publish

import (
	"maps"

	apiv1 "eridian/api/v1"
)

// keyProblems refuse what gives an edge more signing keys than a snapshot
// may hold: the edge would reject the whole snapshot, and with it every
// change of its other services. An edge that has too many already is no
// reason to refuse a change that adds none.
func keyProblems(c *edgeChange) ([]apiv1.ValidationProblem, error) {
	if c.next.SignedURLs == nil {
		return nil, nil
	}
	ro, err := ReadRollouts(c.r)
	if err != nil {
		return nil, err
	}
	// Both versions of a service in a staged rollout count, so that it can
	// go either way.
	var others []*apiv1.Service
	all := map[string]bool{}
	add := func(set map[string]bool, sv *apiv1.Service) {
		if sv != nil && sv.SignedURLs != nil {
			for _, id := range sv.SignedURLs.KeyIDs {
				set[id] = true
			}
		}
	}
	note := func(sv *apiv1.Service) {
		if sv.SignedURLs != nil {
			others = append(others, sv)
			add(all, sv)
		}
	}
	for i := range c.svcs {
		if c.svcs[i].ID != c.next.ID {
			note(&c.svcs[i])
			ro.Previous(c.svcs[i], note)
		}
	}
	add(all, c.next)
	if len(all) <= apiv1.MaxNodeURLKeys {
		return nil, nil // not even one edge with every service
	}
	live, keys := Live(c.nodes), map[string]map[string]bool{} // node ID -> key IDs
	place := func(sv *apiv1.Service) error {
		members, err := selectedMembers(c.r, *sv, c.nodes)
		if err != nil {
			return err
		}
		for _, n := range placedEdges(sv, live, members) {
			if keys[n.ID] == nil {
				keys[n.ID] = map[string]bool{}
			}
			add(keys[n.ID], sv)
		}
		return nil
	}
	for _, sv := range others {
		if err := place(sv); err != nil {
			return nil, err
		}
	}
	with := map[string]int{}
	for _, n := range c.edges {
		set := maps.Clone(keys[n.ID])
		if set == nil {
			set = map[string]bool{}
		}
		add(set, c.next)
		with[n.ID] = len(set)
	}
	if c.cur != nil {
		if err := place(c.cur); err != nil {
			return nil, err
		}
	}
	var over []string
	for _, n := range c.edges {
		if with[n.ID] > apiv1.MaxNodeURLKeys && with[n.ID] > len(keys[n.ID]) {
			over = append(over, n.Name)
		}
	}
	if len(over) == 0 {
		return nil, nil
	}
	return []apiv1.ValidationProblem{problemf(apiv1.SeverityError, "signed_urls.key_ids", "too_many_signing_keys",
		"a server can hold at most %d signing keys, and this service would give more to %s; use a key that is there already, or other servers",
		apiv1.MaxNodeURLKeys, names(over))}, nil
}
