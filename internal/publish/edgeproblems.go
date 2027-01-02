package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Checks of the edge features on the controller (contract v47, sections 4.4,
// 4.5 and 13.3): what a draft preview says, what a write refuses, and what a
// change takes away from a service's protection.

func (s *Service) built(f apiv1.EdgeFeature) bool {
	if s.opts.BuiltFeatures != nil {
		return slices.Contains(s.opts.BuiltFeatures, f)
	}
	return slices.Contains(builtFeatures, f)
}

// allServices reads every stored service.
func allServices(r *store.ReadTx) ([]apiv1.Service, error) {
	var out []apiv1.Service
	err := listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
		sv, err := decodeService(res)
		out = append(out, sv)
		return err == nil, err
	})
	return out, err
}

// edgePolicy is the policy of the stored services. With next, next replaces
// (or joins) the stored one.
func (s *Service) edgePolicy(r *store.ReadTx, next *apiv1.Service) (*EdgePolicy, []apiv1.Service, error) {
	svcs, err := allServices(r)
	if err != nil {
		return nil, nil, err
	}
	ro, err := ReadRollouts(r)
	if err != nil {
		return nil, nil, err
	}
	with := svcs
	if next != nil {
		with = slices.DeleteFunc(slices.Clone(svcs), func(sv apiv1.Service) bool { return sv.ID == next.ID })
		with = append(with, *next)
	}
	return &EdgePolicy{Guards: ComputeGuards(with, ro), Reports: s.opts.EdgeReports}, svcs, nil
}

func names(l []string) string {
	const shown = 5
	if len(l) > shown {
		return fmt.Sprintf("%s and %d more", strings.Join(l[:shown], ", "), len(l)-shown)
	}
	return strings.Join(l, ", ")
}

// verb is one for a single thing and many for others.
func verb(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func itThem(n int) string { return verb(n, "it", "them") }
func servers(n int) string {
	if n == 1 {
		return "1 server"
	}
	return fmt.Sprintf("%d servers", n)
}

func featureTexts(l []apiv1.EdgeFeature) string {
	out := make([]string, len(l))
	for i, f := range l {
		out[i] = f.Text()
	}
	return strings.Join(out, ", ")
}

func nodeNames(nodes []apiv1.NodeIdentity) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Name
	}
	return out
}

// placedEdges are the live nodes sv is placed on, whether or not they
// support its features.
func placedEdges(sv *apiv1.Service, nodes []apiv1.NodeIdentity, members map[string]apiv1.ShareMember) []apiv1.NodeIdentity {
	var out []apiv1.NodeIdentity
	for _, n := range nodes {
		if _, m := members[n.ID]; Delivers(*sv, n, m) {
			out = append(out, n)
		}
	}
	return out
}

func problemf(sev apiv1.ProblemSeverity, field, reason, format string, a ...any) apiv1.ValidationProblem {
	return apiv1.ValidationProblem{Severity: sev, Code: apiv1.CodeFailedPrecondition, Field: field, Message: fmt.Sprintf(format, a...),
		Details: map[string]string{"reason": reason}}
}

// featureProblem adds the feature p is about, which its field does not tell
// (access.allow_ips and access.deny_ips are one feature).
func featureProblem(f apiv1.EdgeFeature, p apiv1.ValidationProblem) apiv1.ValidationProblem {
	p.Details["feature"] = string(f)
	return p
}

// unbuiltProblems are errors for settings this build has no step for.
func (s *Service) unbuiltProblems(next *apiv1.Service) []apiv1.ValidationProblem {
	var out []apiv1.ValidationProblem
	used := apiv1.UsedEdgeFeatures(&next.EdgeFeatures, next.Cache)
	if next.Delivery.Site() {
		used = append(used, apiv1.FeatureSite)
	}
	for _, f := range used {
		if !s.built(f) {
			field := next.EdgeFeatureField(f)
			out = append(out, featureProblem(f, problemf(apiv1.SeverityError, field, "feature_not_built", "this version of Eridian does not support %s (%s) yet", f.Text(), field)))
		}
	}
	return out
}

// supportProblems compare what next needs with what its edges report.
func supportProblems(pol *EdgePolicy, next *apiv1.Service, edges []apiv1.NodeIdentity) []apiv1.ValidationProblem {
	if pol.Reports == nil {
		return nil
	}
	var (
		out     []apiv1.ValidationProblem
		without = map[apiv1.EdgeFeature][]string{}
		lacking int
		need    = pol.Requires(next)
		wants   = slices.DeleteFunc(apiv1.UsedEdgeFeatures(&next.EdgeFeatures, next.Cache), apiv1.EdgeFeature.Protecting)
	)
	for _, n := range edges {
		if m := pol.lacks(need, n.ID); len(m) > 0 {
			lacking++
			for _, f := range m {
				without[f] = append(without[f], n.Name)
			}
		}
		for _, f := range pol.lacks(wants, n.ID) {
			without[f] = append(without[f], n.Name)
		}
	}
	for _, f := range need {
		l := without[f]
		switch {
		case len(l) == 0:
		case lacking == len(edges):
			out = append(out, featureProblem(f, problemf(apiv1.SeverityError, next.EdgeFeatureField(f), reasonUnsupported,
				"no server would serve this service: %s %s a version without %s; upgrade %s first", names(l), verb(len(l), "runs", "run"), f.Text(), itThem(len(l)))))
		default:
			out = append(out, featureProblem(f, problemf(apiv1.SeverityWarning, next.EdgeFeatureField(f), reasonUnsupported,
				"%s %s a version without %s and will not serve this service: %s; upgrade %s first", servers(len(l)), verb(len(l), "runs", "run"), f.Text(), names(l), itThem(len(l)))))
		}
	}
	for _, f := range wants {
		if l := without[f]; len(l) > 0 {
			out = append(out, featureProblem(f, problemf(apiv1.SeverityWarning, next.EdgeFeatureField(f), reasonUnsupported,
				"%s %s a version without %s and will serve this service without it: %s", servers(len(l)), verb(len(l), "runs", "run"), f.Text(), names(l))))
		}
	}
	if loading := loadingDatabase(pol, next, edges); len(loading) > 0 {
		out = append(out, featureProblem(apiv1.FeatureCountryRules, problemf(apiv1.SeverityError, next.EdgeFeatureField(apiv1.FeatureCountryRules),
			reasonDatabase, "%s still loading the country database: %s", serversAre(len(loading)), names(nodeNames(loading)))))
	}
	return out
}

// Reasons (problem detail "reason") that depend on the edges' state.
const (
	reasonUnsupported = "unsupported"
	reasonDatabase    = "country_database_loading"
)

// loadingDatabase lists the edges that cannot answer sv's country rules
// yet, because they have not loaded the database (section 10.3).
func loadingDatabase(pol *EdgePolicy, sv *apiv1.Service, edges []apiv1.NodeIdentity) []apiv1.NodeIdentity {
	if !sv.Access.Countries() || pol.Reports == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(edges), func(n apiv1.NodeIdentity) bool {
		rep, known := pol.Reports(n.ID)
		return !known || !rep.Has(apiv1.FeatureCountryRules) || rep.GeoIPSHA256 != ""
	})
}

// edgeChange is a change from cur (nil: new service) to next with what is
// needed to judge it. before and after are the policies without and with it;
// before may be nil, it is then read when needed.
type edgeChange struct {
	r             *store.ReadTx
	before, after *EdgePolicy
	svcs          []apiv1.Service // as stored
	cur, next     *apiv1.Service
	nodes         []apiv1.NodeIdentity
	edges         []apiv1.NodeIdentity // next is placed on
}

// ownProblems are the problems next has by itself. Only those the change
// adds are errors: a state that was there before must not block other
// settings, and the edges refuse what they cannot protect in any case.
func (s *Service) ownProblems(c *edgeChange) ([]apiv1.ValidationProblem, error) {
	out := append(s.unbuiltProblems(c.next), supportProblems(c.after, c.next, c.edges)...)
	failed := func(p apiv1.ValidationProblem) bool { return p.Severity == apiv1.SeverityError }
	if c.cur == nil || !slices.ContainsFunc(out, failed) {
		return out, nil
	}
	if c.before == nil {
		var err error
		if c.before, _, err = s.edgePolicy(c.r, nil); err != nil {
			return nil, err
		}
	}
	members, err := selectedMembers(c.r, *c.cur, c.nodes)
	if err != nil {
		return nil, err
	}
	was := placedEdges(c.cur, Live(c.nodes), members)
	key := func(p apiv1.ValidationProblem) string { return p.Details["reason"] + " " + p.Details["feature"] }
	had := map[string]bool{}
	for _, p := range append(s.unbuiltProblems(c.cur), supportProblems(c.before, c.cur, was)...) {
		had[key(p)] = had[key(p)] || failed(p)
	}
	// The database is a matter of each server.
	loading := loadingDatabase(c.before, c.cur, was)
	if slices.ContainsFunc(loadingDatabase(c.after, c.next, c.edges), func(n apiv1.NodeIdentity) bool {
		return !slices.ContainsFunc(loading, func(o apiv1.NodeIdentity) bool { return o.ID == n.ID })
	}) {
		delete(had, reasonDatabase+" "+string(apiv1.FeatureCountryRules))
	}
	for i := range out {
		if had[key(out[i])] {
			out[i].Severity = apiv1.SeverityWarning
		}
	}
	return out, nil
}

func serversAre(n int) string { return servers(n) + " " + verb(n, "is", "are") }

// checkEdge refuses, on a direct write of sv over the stored version, what
// the preview shows as an error.
func (s *Service) checkEdge(r *store.ReadTx, sv *apiv1.Service) error {
	return s.checkEdgeChange(r, sv, func(string) bool { return false })
}

// checkEdgeRollback is checkEdge for a rollback: what the edges can do at
// the moment never keeps a service from getting its protection back.
func (s *Service) checkEdgeRollback(r *store.ReadTx, sv *apiv1.Service) error {
	return s.checkEdgeChange(r, sv, func(reason string) bool { return reason == reasonUnsupported || reason == reasonDatabase })
}

func (s *Service) checkEdgeChange(r *store.ReadTx, sv *apiv1.Service, ignore func(reason string) bool) error {
	c := &edgeChange{r: r, next: sv}
	var err error
	if c.cur, err = loadServiceOpt(r, sv.ID); err != nil {
		return err
	}
	if c.after, c.svcs, err = s.edgePolicy(r, sv); err != nil {
		return err
	}
	if len(c.after.Requires(sv)) > 0 {
		if c.nodes, err = readNodes(r); err != nil {
			return err
		}
		members, err := selectedMembers(r, *sv, c.nodes)
		if err != nil {
			return err
		}
		c.edges = placedEdges(sv, Live(c.nodes), members)
	}
	probs, err := s.ownProblems(c)
	if err != nil {
		return err
	}
	keys, err := keyProblems(c)
	if err != nil {
		return err
	}
	probs = append(probs, keys...)
	for _, p := range probs {
		if p.Severity == apiv1.SeverityError && !ignore(p.Details["reason"]) {
			if p.Details["reason"] == reasonDatabase {
				// Only stored services and drafts make edges load it.
				p.Message += "; save this change as a draft, which makes them load it, and publish the draft when they have"
			}
			return &apiv1.Error{Code: p.Code, Field: p.Field, Message: p.Message, Details: p.Details}
		}
	}
	for _, check := range saveChecks {
		if err := check(r, sv); err != nil {
			return err
		}
	}
	return nil
}

// describe names another service to a caller who may read it.
func describe(may func(string) bool, o *apiv1.Service) string {
	if may(o.CustomerID) {
		return fmt.Sprintf("service %q", o.Name)
	}
	return "another service"
}

// edgeProblems are the preview's problems from the edge features of next and
// from what next does to other services.
func (s *Service) edgeProblems(ctx context.Context, r *store.ReadTx, before, after *EdgePolicy, svcs []apiv1.Service, cur, next *apiv1.Service, nodes []apiv1.NodeIdentity,
	members map[string]apiv1.ShareMember) ([]apiv1.ValidationProblem, error) {
	live := Live(nodes)
	edges := placedEdges(next, live, members)
	change := &edgeChange{r: r, before: before, after: after, svcs: svcs, cur: cur, next: next, nodes: nodes, edges: edges}
	out, err := s.ownProblems(change)
	if err != nil {
		return nil, err
	}
	keys, err := keyProblems(change)
	if err != nil {
		return nil, err
	}
	out = append(out, keys...)
	may := mayReadService(ctx)
	protectedNow := len(next.Protections()) > 0
	for i := range svcs {
		o := &svcs[i]
		if o.ID == next.ID {
			continue
		}
		// A parent on the same domain must know the paths to refuse.
		if was, now := before.GuardedPrefixes(o), after.GuardedPrefixes(o); len(now) > 0 && !slices.Equal(was, now) && after.Reports != nil {
			om, err := selectedMembers(r, *o, nodes)
			if err != nil {
				return nil, err
			}
			oe := placedEdges(o, live, om)
			var old []apiv1.NodeIdentity
			for _, n := range oe {
				if len(after.lacks([]apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}, n.ID)) > 0 {
					old = append(old, n)
				}
			}
			if len(old) > 0 {
				tail := "will stop serving it"
				if len(old) == len(oe) {
					tail = "will stop serving it, so no server would serve it any more"
				}
				p := problemf(apiv1.SeverityWarning, "path_prefix", "parent_unsupported",
					"%s on the same domain also answers %s and must refuse %s from now on; %s %s an older version and %s: %s; upgrade %s first",
					describe(may, o), strings.Join(now, ", "), itThem(len(now)), servers(len(old)), verb(len(old), "runs", "run"), tail, names(nodeNames(old)), itThem(len(old)))
				if may(o.CustomerID) {
					p.Details["service_id"] = o.ID
				}
				out = append(out, p)
			}
		}
		out = append(out, exposureProblems(may, next, protectedNow, o)...)
	}
	for _, l := range lostProtection(cur, next) {
		out = append(out, problemf(apiv1.SeverityWarning, l.field, "unprotect", "this change removes %s from the service; publishing it needs allow_unprotect", l.text))
	}
	if cur != nil {
		for _, w := range apiv1.WeakerAccess(cur.Access, next.Access) {
			out = append(out, problemf(apiv1.SeverityWarning, w.Field, apiv1.ReasonProtectionWeakened, "this change weakens the protection: %s", w.Text))
		}
	}
	if cur != nil {
		if o := exposedBy(cur, next, svcs); o != nil {
			out = append(out, problemf(apiv1.SeverityWarning, "path_prefix", "unprotect",
				"the paths below %s that this service protected will be answered by %s; publishing it needs allow_unprotect", cur.PathPrefix, describe(may, o)))
		}
	}
	old, err := s.lookupProblems(r, next, live)
	if err != nil {
		return nil, err
	}
	out = append(out, old...)
	in := &previewInput{r: r, cur: cur, next: next, edges: edges}
	for _, hook := range previewHooks {
		ps, err := hook(in)
		if err != nil {
			return nil, err
		}
		out = append(out, ps...)
	}
	return out, nil
}

// sameFiles reports whether two share folders are the same or one contains
// the other.
func sameFiles(a, b string) bool {
	x, y := foldPath(a)+"/", foldPath(b)+"/"
	return a == "" || b == "" || strings.HasPrefix(x, y) || strings.HasPrefix(y, x)
}

// exposureProblems warn when content that one of next and o protects is
// also served by the other without protection: guarded prefixes cover paths
// on one domain, not the same files under another name.
func exposureProblems(may func(string) bool, next *apiv1.Service, protected bool, o *apiv1.Service) []apiv1.ValidationProblem {
	if protected == (len(o.Protections()) > 0) {
		return nil
	}
	shared := func(a, b *apiv1.Service) bool { // a's cache copies are b's files
		return a.Origin.IsProxy() && a.Cache.ShareOn() && !b.Origin.IsProxy() && b.Origin.ShareID == a.Cache.Share.ShareID
	}
	var field, msg string
	switch files := !next.Origin.IsProxy() && !o.Origin.IsProxy() && next.Origin.ShareID == o.Origin.ShareID && sameFiles(next.Origin.Path, o.Origin.Path); {
	case files && protected:
		field, msg = "origin.path", fmt.Sprintf("%s serves files of the same share folder without protection", describe(may, o))
	case files:
		field, msg = "origin.path", fmt.Sprintf("%s protects files of the same share folder; this service serves them without protection", describe(may, o))
	case protected && shared(next, o):
		field, msg = "cache.share", fmt.Sprintf("cache.share copies the protected content into a share that %s serves without protection", describe(may, o))
	case !protected && shared(o, next):
		field, msg = "origin.share_id", fmt.Sprintf("%s copies protected content into this share; this service serves it without protection", describe(may, o))
	default:
		return nil
	}
	p := problemf(apiv1.SeverityWarning, field, "same_content", "%s", msg)
	if may(o.CustomerID) {
		p.Details["service_id"] = o.ID
	}
	return []apiv1.ValidationProblem{p}
}

// ---- lost protection ----

type lostSetting struct{ field, text string }

// lostProtection lists the protecting settings of cur that next lacks (next
// nil: all of them).
func lostProtection(cur, next *apiv1.Service) []lostSetting {
	if cur == nil {
		return nil
	}
	var none apiv1.Service
	if next == nil {
		next = &none
	}
	var out []lostSetting
	if cur.SignedURLs != nil && next.SignedURLs == nil {
		out = append(out, lostSetting{"signed_urls", "signed URLs"})
	}
	for _, f := range apiv1.LostAccess(cur.Access, next.Access) {
		text := "the list " + f
		if f == "access" {
			text = "the access rules"
		} else if f == "access.allow_ips" && next.Access.AllowsEveryone() {
			text = "the protection of access.allow_ips, which now covers all addresses,"
		} else if f == "access.allow_ips" && apiv1.OpensAllowList(cur.Access, next.Access) {
			text = "the limit to the addresses in access.allow_ips, which country rules turn into a list of exceptions,"
		}
		out = append(out, lostSetting{f, text})
	}
	return out
}

// exposedBy returns a service that would answer paths cur protects once
// cur is gone (next nil) or became next: next no longer covers them, or
// covers them behind a longer prefix.
func exposedBy(cur, next *apiv1.Service, svcs []apiv1.Service) *apiv1.Service {
	if len(cur.Protections()) == 0 {
		return nil
	}
	covers := func(sv *apiv1.Service, d string) bool {
		return slices.Contains(sv.Domains, d) && strings.HasPrefix(foldPath(cur.PathPrefix), foldPath(sv.PathPrefix))
	}
	for _, d := range cur.Domains {
		keep := next != nil && covers(next, d)
		for i := range svcs {
			o := &svcs[i]
			if o.ID != cur.ID && covers(o, d) && len(o.PathPrefix) < len(cur.PathPrefix) && (!keep || len(o.PathPrefix) > len(next.PathPrefix)) {
				return o
			}
		}
	}
	return nil
}

// WriteOption changes how a service write is checked.
type WriteOption func(*writeOptions)

type writeOptions struct{ unprotect bool }

// AllowUnprotect lets a write remove protection from a service. Without it
// such a write is refused, because a client that does not know a protecting
// setting drops it when it writes the service back.
func AllowUnprotect(o *writeOptions) { o.unprotect = true }

// checkUnprotect refuses a change from cur to next (nil: deleted) that
// removes protection, unless opts allow it. It returns the fields removed.
func (s *Service) checkUnprotect(ctx context.Context, r *store.ReadTx, cur, next *apiv1.Service, opts []WriteOption) ([]string, error) {
	var o writeOptions
	for _, f := range opts {
		f(&o)
	}
	if cur == nil || len(cur.Protections()) == 0 {
		return nil, nil
	}
	var lost []lostSetting
	if next != nil {
		lost = lostProtection(cur, next)
	}
	svcs, err := allServices(r)
	if err != nil {
		return nil, err
	}
	open := exposedBy(cur, next, svcs)
	if len(lost) == 0 && open == nil {
		return nil, nil
	}
	var fields []string
	for _, l := range lost {
		fields = append(fields, l.field)
	}
	msg := ""
	if len(lost) > 0 {
		msg = "this removes " + lost[0].text + " from the service"
	} else {
		fields = []string{"path_prefix"}
		msg = fmt.Sprintf("the paths below %s that this service protects would be answered by %s", cur.PathPrefix, describe(mayReadService(ctx), open))
	}
	if !o.unprotect {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s; repeat the request with allow_unprotect=1 if that is intended", msg).
			WithField(fields[0]).WithDetail("reason", "unprotect").WithDetail("fields", strings.Join(fields, ","))
	}
	return fields, nil
}

// protectionChange names the protecting settings a change adds and removes
// (nil: none).
func protectionChange(cur, next *apiv1.Service) *apiv1.ProtectionChange {
	fields := func(l []lostSetting) (out []string) {
		for _, x := range l {
			out = append(out, x.field)
		}
		return out
	}
	var c apiv1.ProtectionChange
	if next != nil {
		var was apiv1.Service
		if cur != nil {
			was = *cur
		}
		c.Added = fields(lostProtection(next, &was))
	}
	if cur != nil {
		c.Removed = fields(lostProtection(cur, next))
	}
	if len(c.Added)+len(c.Removed) == 0 {
		return nil
	}
	return &c
}

// changeEvent is eventData with what the change from cur did.
func changeEvent(cur *apiv1.Service, next apiv1.Service) json.RawMessage {
	d := eventFields(next)
	if cur != nil {
		d["changed_fields"] = specChanges(cur, specOf(next))
	}
	if c := protectionChange(cur, &next); c != nil {
		d["protection"] = c
	}
	return mustJSON(d)
}

// appendUnprotected audits a write that removed protection on purpose.
func appendUnprotected(tx *store.Tx, actor apiv1.Actor, sv *apiv1.Service, fields []string, how string) error {
	if len(fields) == 0 {
		return nil
	}
	_, err := tx.Append(apiv1.Event{Type: "service.protection_removed", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceService, ID: sv.ID},
		Data:    mustJSON(map[string]any{"name": sv.Name, "customer_id": sv.CustomerID, "fields": fields, "by": how})})
	return err
}
