package publish

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign"
)

// Which edges may have which services (contract v47, section 4). A service
// with a protecting feature goes only to edges that have the feature, and a
// service whose path covers a protected one gets the protected paths to
// refuse. EdgePolicy is the one place that decides it, for snapshots, zone
// routes, cache sync, placement and previews.

// EdgeReports gives an edge's last report. known is false for a node that
// was never heard from: it is treated as supporting everything, which is
// safe, because an old edge does not read what it cannot protect
// (ClusterSnapshot.MarshalJSON).
type EdgeReports func(nodeID string) (rep apiv1.EdgeReport, known bool)

// EdgePolicy decides from the protected paths and the edges' reports. nil
// knows neither.
type EdgePolicy struct {
	Guards  Guards
	Reports EdgeReports
}

// Requires lists the protecting features an edge needs to have sv, in
// EdgeFeatureList order, then FeatureSite for a site service (contract v51):
// not a protection, but an edge without it must not serve sv either.
func (p *EdgePolicy) Requires(sv *apiv1.Service) []apiv1.EdgeFeature {
	out := sv.Protections()
	if len(p.GuardedPrefixes(sv)) > 0 {
		out = append(out, apiv1.FeatureGuardedPrefixes)
	}
	if sv.Delivery.Site() {
		out = append(out, apiv1.FeatureSite)
	}
	return out
}

// GuardedPrefixes lists the paths below sv's prefix that it must refuse.
func (p *EdgePolicy) GuardedPrefixes(sv *apiv1.Service) []string {
	if p == nil {
		return nil
	}
	return p.Guards.For(sv)
}

// Missing lists the features sv requires and node nodeID is known not to
// have.
func (p *EdgePolicy) Missing(sv *apiv1.Service, nodeID string) []apiv1.EdgeFeature {
	if p == nil || p.Reports == nil {
		return nil
	}
	return p.lacks(p.Requires(sv), nodeID)
}

func (p *EdgePolicy) lacks(want []apiv1.EdgeFeature, nodeID string) []apiv1.EdgeFeature {
	if len(want) == 0 || p.Reports == nil {
		return nil
	}
	rep, known := p.Reports(nodeID)
	if !known {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(want), rep.Has)
}

// Supports reports whether node nodeID may have sv.
func (p *EdgePolicy) Supports(sv *apiv1.Service, nodeID string) bool {
	return len(p.Missing(sv, nodeID)) == 0
}

// deliver is ToNodeService with what the edge has to protect.
func (p *EdgePolicy) deliver(sv apiv1.Service) apiv1.NodeService {
	ns := ToNodeService(sv)
	ns.Requires, ns.GuardedPrefixes = p.Requires(&sv), p.GuardedPrefixes(&sv)
	return ns
}

// Guards are the paths of protected services by the version (guardKey) of
// each service that would otherwise answer them, ready for delivery.
type Guards map[string][]string

// guardKey names a version of sv: during a staged rollout the previous one
// may have another prefix.
func guardKey(sv *apiv1.Service) string { return sv.ID + " " + sv.PathPrefix }

// ComputeGuards finds, for every service, the protected services on one of
// its domains with a longer prefix below its own. services are all stored
// ones, also those held from delivery or not placed anywhere, so that their
// paths stay closed. During a staged rollout the previous and the new
// version count, because edges have either.
func ComputeGuards(services []apiv1.Service, ro Rollouts) Guards {
	type protected struct{ id, prefix, fold string }
	byDomain := map[string][]protected{} // sorted by fold below
	versions := func(i int, f func(sv *apiv1.Service)) {
		f(&services[i])
		ro.Previous(services[i], f)
	}
	for i := range services {
		versions(i, func(sv *apiv1.Service) {
			if len(sv.Protections()) == 0 || apiv1.ValidatePathPrefix(sv.PathPrefix) != nil {
				return
			}
			for _, d := range sv.Domains {
				byDomain[d] = append(byDomain[d], protected{sv.ID, sv.PathPrefix, foldPath(sv.PathPrefix)})
			}
		})
	}
	if len(byDomain) == 0 {
		return nil
	}
	order := func(a, b protected) int {
		return cmp.Or(strings.Compare(a.fold, b.fold), strings.Compare(a.prefix, b.prefix))
	}
	for _, l := range byDomain {
		slices.SortFunc(l, order)
	}
	found := map[string][]protected{}
	for i := range services {
		versions(i, func(sv *apiv1.Service) {
			f, key := foldPath(sv.PathPrefix), guardKey(sv)
			for _, d := range sv.Domains {
				l := byDomain[d]
				// The prefixes that start with f are next to each other.
				at, _ := slices.BinarySearchFunc(l, f, func(x protected, f string) int { return strings.Compare(x.fold, f) })
				for ; at < len(l) && strings.HasPrefix(l[at].fold, f); at++ {
					if l[at].id != sv.ID && len(l[at].fold) > len(f) {
						found[key] = append(found[key], l[at])
					}
				}
			}
		})
	}
	out := Guards{}
	for key, l := range found {
		// Leave out what another one of the same version covers: in this
		// order it comes right after it.
		slices.SortFunc(l, order)
		var kept []string
		last := ""
		for _, x := range l {
			if last == "" || !strings.HasPrefix(x.fold, last) {
				kept, last = append(kept, x.prefix), x.fold
			}
		}
		slices.Sort(kept)
		out[key] = slices.Clip(kept)
	}
	return out
}

// Previous calls f with the version of sv that servers of later stages
// still have, if any.
func (ro Rollouts) Previous(sv apiv1.Service, f func(*apiv1.Service)) {
	if a := ro[sv.ID]; a != nil && a.to == sv.Revision && a.previous != nil {
		f(a.previous)
	}
}

// For lists the guarded prefixes below sv's prefix, sorted, without those
// that another one covers. sv is one of the versions the guards were
// computed from. Every edge gets the same slice; do not change it.
func (g Guards) For(sv *apiv1.Service) []string {
	if len(g) == 0 {
		return nil
	}
	return g[guardKey(sv)]
}

// foldPath maps paths that differ only in letter case to one string. Some
// file systems find a file in any letter case, so a guard must, too.
func foldPath(p string) string {
	plain := true
	for i := 0; i < len(p); i++ {
		if c := p[i]; c >= utf8.RuneSelf || 'A' <= c && c <= 'Z' {
			plain = false
			break
		}
	}
	if plain {
		return p
	}
	return strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf {
			// The smallest rune of the folding orbit; for a few letters
			// (the Kelvin sign) that is an ASCII one.
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if f < r {
					r = f
				}
			}
		}
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, p)
}

// guards reports whether one of the folded prefixes covers request path p,
// also when p names the folder without its slash, or in a way that some
// origin servers read as the folder (urlsign.AnyReading, plainSegments).
func guards(folded []string, p string) bool {
	if len(folded) == 0 {
		return false
	}
	covered := func(f string) bool {
		return slices.ContainsFunc(folded, func(g string) bool { return strings.HasPrefix(f, g) || f+"/" == g })
	}
	reads := func(p string) bool {
		if covered(foldPath(p)) {
			return true
		}
		q := plainSegments(p)
		return q != p && covered(foldPath(q))
	}
	// A name encoded twice is another name. Only a path that may go back to
	// a folder above is looked at in every spelling.
	return reads(p) || urlsign.HasDotSegment(p) && urlsign.AnyReading(p, reads)
}

// plainSegments reads p like the most lenient origin server
// (urlsign.PlainSegment). A segment that is then "." or empty is left out,
// and ".." goes back one, as in "/x/..;/private/".
func plainSegments(p string) string {
	if !strings.ContainsAny(p, ";:. ") {
		return p
	}
	segs := strings.Split(p, "/")
	out := segs[:0:0]
	for i, s := range segs {
		if i == 0 || s == "" && i == len(segs)-1 {
			out = append(out, s)
			continue
		}
		switch s = urlsign.PlainSegment(s); s {
		case "..":
			if len(out) > 1 {
				out = out[:len(out)-1]
			}
		case "":
		default:
			out = append(out, s)
		}
	}
	return strings.Join(out, "/")
}
