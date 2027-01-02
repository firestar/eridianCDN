package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// Delivery of edge features (contract v47): what services need, what edges
// report, and the wire form that keeps protected services away from edges
// that do not know the protection.

const (
	maxFeatureNames = 64
	// MaxNodeURLKeys bounds the signing key references of a snapshot.
	MaxNodeURLKeys = 2000
)

// FeatureUnreadable is not a feature: NodeService's JSON reader adds it to
// Requires when a setting has a type this build does not expect. No edge has
// it, so the service is refused, also after it was stored and read again.
const FeatureUnreadable EdgeFeature = "unreadable_settings"

var featureNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// validateFeatureNames checks the form only: names of newer builds pass, and
// the reader decides what an unknown name means.
func validateFeatureNames(l []EdgeFeature, field string) error {
	if len(l) > maxFeatureNames {
		return Errorf(CodeInvalidArgument, "at most %d features", maxFeatureNames).WithField(field)
	}
	seen := map[EdgeFeature]bool{}
	for i, f := range l {
		if !featureNameRe.MatchString(string(f)) || seen[f] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate feature %q", f).WithField(indexed(field, i))
		}
		seen[f] = true
	}
	return nil
}

func indexed(field string, i int) string { return fmt.Sprintf("%s[%d]", field, i) }

// EdgeReport is what an edge says about its features in every heartbeat.
// Edges before contract v47 send none.
type EdgeReport struct {
	// Features this build has. A feature is listed only when its step is
	// built, never because the build knows the setting.
	Features []EdgeFeature `json:"features"`
	// GeoIPSHA256 is the loaded country database (empty: none).
	GeoIPSHA256 string `json:"geoip_sha256,omitempty"`
	// LogDropped counts access log lines dropped since the agent started.
	LogDropped uint64 `json:"log_dropped,omitempty"`
}

// Has reports whether r lists f.
func (r *EdgeReport) Has(f EdgeFeature) bool { return slices.Contains(r.Features, f) }

func (r *EdgeReport) validate() error {
	if err := validateFeatureNames(r.Features, "edge.features"); err != nil {
		return err
	}
	if r.GeoIPSHA256 != "" && !ValidSHA256Hex(r.GeoIPSHA256) {
		return NewError(CodeInvalidArgument, "geoip_sha256 must be 64 lowercase hex digits").WithField("edge.geoip_sha256")
	}
	return nil
}

// LookupEdgeDecides is the lookup feature behind NodeRoute.EdgeDecides. It
// is no edge feature, so EdgeFeatureList does not have it.
const LookupEdgeDecides EdgeFeature = "edge_decides"

// LookupReport is what a lookup says about its features in every heartbeat.
// Lookups before contract v47 send none.
type LookupReport struct {
	Features []EdgeFeature `json:"features"`
}

// Has reports whether r lists f.
func (r *LookupReport) Has(f EdgeFeature) bool { return slices.Contains(r.Features, f) }

// NodeURLKey names a signing key an edge fetches over the control
// connection; the key itself is never in a snapshot.
type NodeURLKey struct {
	ID       string `json:"id"` // scred_...
	Revision uint64 `json:"revision"`
}

func validateNodeURLKeys(keys []NodeURLKey) error {
	if len(keys) > MaxNodeURLKeys {
		return Errorf(CodeInvalidArgument, "at most %d signing keys", MaxNodeURLKeys).WithField("url_keys")
	}
	seen := map[string]bool{}
	for i, k := range keys {
		if ValidateID(k.ID, PrefixStoredCredential) != nil || seen[k.ID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate signing key").WithField(indexed("url_keys", i) + ".id")
		}
		if k.Revision == 0 {
			return NewError(CodeInvalidArgument, "revision starts at 1").WithField(indexed("url_keys", i) + ".revision")
		}
		seen[k.ID] = true
	}
	return nil
}

// Needs lists the protecting features s needs: Requires, and those of its
// own settings and guarded prefixes should Requires lack them. A site
// service also needs FeatureSite (contract v51), and a delivery mode this
// build does not know FeatureUnreadable.
func (s *NodeService) Needs() []EdgeFeature {
	site := s.Delivery.need()
	if len(s.Requires) == 0 && s.SignedURLs == nil && s.Access == nil && len(s.GuardedPrefixes) == 0 && site == "" {
		return nil
	}
	out := slices.Clone(s.Requires)
	own := s.Protections()
	if len(s.GuardedPrefixes) > 0 {
		own = append(own, FeatureGuardedPrefixes)
	}
	if site != "" {
		own = append(own, site)
	}
	for _, f := range own {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func validateEdgeDelivery(s *NodeService) error {
	// The settings themselves are not checked here: an edge must be able to
	// refuse one service it does not understand, not the whole snapshot.
	if err := validateFeatureNames(s.Requires, "requires"); err != nil {
		return err
	}
	for i, p := range s.GuardedPrefixes {
		if err := ValidatePathPrefix(p); err != nil {
			return err.(*Error).WithField(indexed("guarded_prefixes", i))
		}
	}
	return nil
}

// nodeServiceJSON is NodeService without its JSON method.
type nodeServiceJSON NodeService

// UnmarshalJSON reads a service. A setting of a type this build does not
// expect, such as one a newer controller changed, must not make the node
// reject the whole snapshot: the service is read without its edge settings
// and Requires gets FeatureUnreadable, so that the edge refuses it.
func (s *NodeService) UnmarshalJSON(b []byte) error {
	v := nodeServiceJSON(*s)
	err := json.Unmarshal(b, &v)
	if te := (*json.UnmarshalTypeError)(nil); errors.As(err, &te) {
		var base nodeServiceJSON
		if rest, cut := withoutEdgeSettings(b); cut && json.Unmarshal(rest, &base) == nil {
			base.Requires = []EdgeFeature{FeatureUnreadable}
			v, err = base, nil
		}
	}
	if err != nil {
		return err
	}
	*s = NodeService(v)
	return nil
}

// withoutEdgeSettings drops the members of contract v47, and delivery of
// v51, from the JSON of a service, and reports whether there were any.
func withoutEdgeSettings(b []byte) ([]byte, bool) {
	settings := jsonFields(reflect.TypeFor[EdgeFeatures]())
	keep := func(ms []jsonMember, drop func(key string) bool) ([]byte, bool) {
		out, cut := []byte{'{'}, false
		for _, m := range ms {
			if drop(strings.ToLower(m.key)) {
				cut = true
				continue
			}
			if len(out) > 1 {
				out = append(out, ',')
			}
			k, _ := json.Marshal(m.key)
			out = append(append(append(out, k...), ':'), m.value...)
		}
		return append(out, '}'), cut
	}
	ms, cutCache := jsonMembers(b), false
	for i, m := range ms {
		if strings.EqualFold(m.key, "cache") && bytes.HasPrefix(m.value, []byte("{")) {
			v, cut := keep(jsonMembers(m.value), func(k string) bool { return k == "negative" })
			ms[i].value, cutCache = v, cutCache || cut
		}
	}
	out, cut := keep(ms, func(k string) bool {
		_, setting := settings[k]
		return setting || k == "requires" || k == "guarded_prefixes" || k == "delivery"
	})
	return out, cut || cutCache
}

// snapshotJSON is ClusterSnapshot without its JSON methods.
type snapshotJSON ClusterSnapshot

// MarshalJSON writes the services that need a protecting feature as
// guarded_services and the others as services. Builds before contract v47 do
// not know guarded_services: they are not told about a service they could
// not protect, whether they read it from the controller or, after a
// downgrade, from their own disk. Builds of v47 to v50 read guarded_services
// but not delivery (v51): a site service always names site_delivery in
// requires on the wire, so they refuse it, also when a caller forgot it.
func (s ClusterSnapshot) MarshalJSON() ([]byte, error) {
	guarded := func(sv NodeService) bool { return len(sv.Needs()) > 0 }
	if slices.ContainsFunc(s.Services, guarded) {
		all := s.Services
		s.Services, s.GuardedServices = nil, nil
		for _, sv := range all {
			if guarded(sv) {
				if f := sv.Delivery.need(); f != "" && !slices.Contains(sv.Requires, f) {
					sv.Requires = append(slices.Clone(sv.Requires), f)
				}
				s.GuardedServices = append(s.GuardedServices, sv)
			} else {
				s.Services = append(s.Services, sv)
			}
		}
	}
	return json.Marshal(snapshotJSON(s))
}

// UnmarshalJSON joins guarded_services into Services, in service ID order.
func (s *ClusterSnapshot) UnmarshalJSON(b []byte) error {
	var w snapshotJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	if len(w.GuardedServices) > 0 {
		w.Services = append(w.Services, w.GuardedServices...)
		slices.SortStableFunc(w.Services, func(a, b NodeService) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	}
	w.GuardedServices = nil
	*s = ClusterSnapshot(w)
	return nil
}
