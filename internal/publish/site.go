package publish

// Site delivery (contract v51, docs/site-mode-contract.md). Package S1 builds
// the edge step in this file and sets siteBuilt. Until then an edge does not
// report apiv1.FeatureSite, so it answers a site service 503 and never in
// files mode (NodeService.Needs), and the controller refuses delivery mode
// site with feature_not_built (unbuiltProblems).
const siteBuilt = false
