package publish

import (
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Registry of the edge features (contract v47, docs/edge-features-contract.md).
// Each feature lives in its own file, which says with one constant whether
// its step is built. An edge reports only built features and the controller
// refuses settings of the others, so a half-finished build cannot appear to
// protect anything.

var builtFeatures = func() []apiv1.EdgeFeature {
	var out []apiv1.EdgeFeature
	for _, f := range []struct {
		name  apiv1.EdgeFeature
		built bool
	}{
		{apiv1.FeatureSignedURLs, signedURLsBuilt},
		{apiv1.FeatureAccessRules, accessRulesBuilt},
		{apiv1.FeatureCountryRules, countryRulesBuilt},
		{apiv1.FeatureGuardedPrefixes, true}, // pipeline.go
		{apiv1.FeatureCompression, compressionBuilt},
		{apiv1.FeatureHeaders, headersBuilt},
		{apiv1.FeatureCORS, corsBuilt},
		{apiv1.FeatureNegativeCache, negativeCacheBuilt},
		{apiv1.FeaturePathRules, pathRulesBuilt},
		{apiv1.FeatureRateLimit, rateLimitBuilt},
		{apiv1.FeatureAccessLog, accessLogBuilt},
		{apiv1.FeatureSite, siteBuilt}, // site.go (contract v51)
	} {
		if f.built {
			out = append(out, f.name)
		}
	}
	return out
}()

// BuiltFeatures lists the edge features this build has.
func BuiltFeatures() []apiv1.EdgeFeature { return slices.Clone(builtFeatures) }

// saveChecks run before a service is stored or rolled out, after its
// settings were found valid; an error names the field.
var saveChecks = []func(r *store.ReadTx, sv *apiv1.Service) error{
	checkURLKeys,   // signedurl.go
	checkRuleLoops, // rules.go
}

// previewInput is what a feature's preview warnings are made from.
type previewInput struct {
	r    *store.ReadTx
	cur  *apiv1.Service // nil: new service
	next *apiv1.Service
	// edges are the nodes next is placed on, whether or not they support it.
	edges []apiv1.NodeIdentity
}

// previewHooks add a feature's own problems to the draft preview.
var previewHooks = []func(in *previewInput) ([]apiv1.ValidationProblem, error){
	previewCompression, previewHeaders, previewCORS, previewNegativeCache, previewSignedURLs, previewAccess, previewRateLimit,
	previewRules, previewAccessLog, previewSite,
}
