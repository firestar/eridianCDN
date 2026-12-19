// Package publish serves explicitly published services on the edge role:
// domain/prefix/listener binding to share roots, target resolution (sites,
// groups and hosts minus exclusions, skipping held and drained nodes), GET,
// HEAD, ranges and TLS. Reserved for card 11; origins and caching (26),
// certificates (27) and rollout (28) build on it.
package publish
