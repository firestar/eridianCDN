package mcpfleet

import (
	"context"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Certificate challenge readiness (card PD5): whether managed
// certificates' domains can be validated with their challenges, or
// whether planned ones could. DNS providers themselves are the
// eridian_dns_providers / eridian_dns_provider_change resource tools.

// CertificateReadinessInput selects what to check.
type CertificateReadinessInput struct {
	Domains    []string                     `json:"domains,omitempty" jsonschema:"check these domains before creating a certificate; empty: every managed certificate"`
	Challenges []apiv1.CertificateChallenge `json:"challenges,omitempty" jsonschema:"per-domain challenge: domain, type (http-01 or dns-01) and dns_provider_id for dns-01; omitted domains use http-01; wildcards need dns-01"`
}

// CertificateReadinessOutput is the readiness of the given domains or of
// every managed certificate.
type CertificateReadinessOutput struct {
	Readiness *apiv1.CertificateReadiness  `json:"readiness,omitempty"`
	Items     []apiv1.CertificateReadiness `json:"items,omitempty"`
}

func (m *module) certificateReadiness(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_certificate_readiness", Title: "Certificate challenge readiness", Group: mcpserver.GroupFleet, Permissions: svcRead, ReadOnly: true,
		Description: "Whether ACME can validate domains with their challenges. HTTP-01: online edges must serve the domain on their HTTP " +
			"listener and public port 80 must reach edge.listen (forward 80, or cloud edges with open_web). DNS-01: the DNS provider " +
			"(eridian_dns_providers) must cover the domain's zone; no inbound port is needed and wildcards work. The controller is never " +
			"reached by the CA. No domains: every managed certificate.",
		Schema: func(in *jsonschema.Schema) {
			n := apiv1.MaxCertificateDomains
			in.Properties["domains"].MaxItems = &n
			in.Properties["challenges"].MaxItems = &n
		},
	}, func(ctx context.Context, c *mcpserver.Call, in CertificateReadinessInput) (CertificateReadinessOutput, error) {
		var out CertificateReadinessOutput
		if len(in.Domains) == 0 {
			if len(in.Challenges) > 0 {
				return out, apiv1.NewError(apiv1.CodeInvalidArgument, "challenges need domains").WithField("challenges")
			}
			var l apiv1.CertificateReadinessList
			if err := get(ctx, c, "/api/v1/certificates/readiness", nil, &l); err != nil {
				return out, err
			}
			out.Items = l.Items
			return out, nil
		}
		req := apiv1.CertificateReadinessRequest{Schema: apiv1.SchemaCertificateReadinessRequest, Domains: in.Domains, Challenges: in.Challenges}
		var rd apiv1.CertificateReadiness
		if err := send(ctx, c, http.MethodPost, "/api/v1/certificates/readiness", 0, req, &rd); err != nil {
			return out, err
		}
		out.Readiness = &rd
		return out, nil
	})
}
