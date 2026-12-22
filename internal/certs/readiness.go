package certs

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// DNS publishes ACME DNS-01 records (card PD5; internal/acmedns.Service).
// Every call is outbound from the controller.
type DNS interface {
	// Present publishes values as TXT records at _acme-challenge.<domain>
	// through provider id and returns once the zone's nameservers answer
	// them.
	Present(ctx context.Context, providerID, domain string, values []string) error
	// CleanUp removes values (others at the name stay).
	CleanUp(ctx context.Context, providerID, domain string, values []string) error
	// Readiness checks provider id for domain.
	Readiness(ctx context.Context, providerID, domain string) []apiv1.CertificateCheck
}

// Edge is an online node serving a domain (control.Service.ACMEEdges).
type Edge struct {
	NodeID string
	Mode   apiv1.ReachMode
	// PublicHTTP is the public address recorded for its HTTP listener
	// (reach role edge_http), "" when none.
	PublicHTTP string
}

// EdgeLister lists the online edges whose snapshot satisfies has
// (control.Service). Optional: without it HTTP-01 readiness counts edges
// through Acks.
type EdgeLister interface {
	ACMEEdges(has func(*apiv1.ClusterSnapshot) bool) []Edge
}

// SetDNS enables DNS-01 (the DNS service is built after the certificate
// service because it needs stored credentials).
func (s *Service) SetDNS(d DNS) {
	s.mu.Lock()
	s.dnsSvc = d
	s.mu.Unlock()
}

func (s *Service) dns() DNS {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dnsSvc != nil {
		return s.dnsSvc
	}
	return s.opts.DNS
}

// answersHTTP reports whether a node with the snapshot answers domain's
// HTTP-01 challenge: it binds domain on the HTTP listener, or runs edge
// and lookup and answers domain as a zone hostname.
func answersHTTP(domain string) func(*apiv1.ClusterSnapshot) bool {
	return func(sn *apiv1.ClusterSnapshot) bool {
		return slices.ContainsFunc(sn.Services, func(sv apiv1.NodeService) bool {
			return slices.Contains(sv.Listeners, apiv1.ListenerHTTP) && slices.Contains(sv.Domains, domain)
		}) || (slices.Contains(sn.Node.Roles, apiv1.RoleEdge) && routes(sn, domain))
	}
}

// lookupOnly reports whether a node answers domain as a zone hostname but
// has no edge role, so nothing on it answers HTTP-01 challenges.
func lookupOnly(domain string) func(*apiv1.ClusterSnapshot) bool {
	return func(sn *apiv1.ClusterSnapshot) bool {
		return !slices.Contains(sn.Node.Roles, apiv1.RoleEdge) && routes(sn, domain)
	}
}

func routes(sn *apiv1.ClusterSnapshot, domain string) bool {
	return slices.ContainsFunc(sn.Routes, func(r apiv1.NodeRoute) bool { return r.Hostname == domain })
}

// Readiness checks domains with challenges: ACME configured, and per
// domain what its challenge needs (HTTP-01: online edges serving it on
// the HTTP listener and public port 80; DNS-01: the provider).
func (s *Service) Readiness(ctx context.Context, domains []string, challenges []apiv1.CertificateChallenge) apiv1.CertificateReadiness {
	out := apiv1.CertificateReadiness{Schema: apiv1.SchemaCertificateReadiness, Domains: []apiv1.DomainReadiness{}}
	a := s.acmeConfig()
	out.ACMEEnabled = a != nil && a.DirectoryURL != ""
	for _, d := range domains {
		cc := apiv1.ChallengeFor(challenges, d)
		dr := apiv1.DomainReadiness{Domain: d, Challenge: cc.Type, DNSProviderID: cc.DNSProviderID, Checks: []apiv1.CertificateCheck{}}
		if !out.ACMEEnabled {
			dr.Checks = append(dr.Checks, apiv1.CertificateCheck{ID: "acme", Status: apiv1.ReadyBlocking, Title: "ACME is off",
				Detail: "No ACME directory is set or its terms are not accepted.", Fix: "Set it up in Settings > Managed certificates (ACME)."})
		}
		switch cc.Type {
		case apiv1.ChallengeDNS01:
			if dns := s.dns(); dns == nil {
				dr.Checks = append(dr.Checks, apiv1.CertificateCheck{ID: "dns_provider", Status: apiv1.ReadyBlocking,
					Title: "DNS-01 is not available on this controller", Fix: "Use HTTP-01 or import a certificate."})
			} else {
				dr.Checks = append(dr.Checks, dns.Readiness(ctx, cc.DNSProviderID, d)...)
			}
		default:
			dr.Checks = append(dr.Checks, s.httpReadiness(d)...)
		}
		dr.Status = apiv1.WorstStatus(dr.Checks)
		out.Domains = append(out.Domains, dr)
	}
	out.Ready = len(out.Domains) > 0
	for _, d := range out.Domains {
		out.Ready = out.Ready && d.Status != apiv1.ReadyBlocking
	}
	return out
}

// port80Help is the explanation every HTTP-01 domain gets.
const port80Help = "The CA connects from the internet to http://%s/.well-known/acme-challenge/ on port 80: DNS for the domain must point at " +
	"these edges and public port 80 must reach edge.listen (7403 by default). Forward 80 to edge.listen at the firewall, or create cloud " +
	"edges with \"Open ports 80 and 443\" (open_web): the managed firewall opens 80/443 and the server redirects them to the edge ports. " +
	"The controller needs no inbound port either way."

func (s *Service) httpReadiness(domain string) []apiv1.CertificateCheck {
	if strings.HasPrefix(domain, "*.") {
		return []apiv1.CertificateCheck{{ID: "wildcard", Status: apiv1.ReadyBlocking, Title: "Wildcards need DNS-01",
			Fix: "Choose DNS-01 for " + domain + "."}}
	}
	var edges []Edge
	known, lookups := false, 0
	if l, ok := s.opts.Acks.(EdgeLister); ok {
		edges, known = l.ACMEEdges(answersHTTP(domain)), true
		lookups = len(l.ACMEEdges(lookupOnly(domain)))
	} else if s.opts.Acks != nil {
		want, _ := s.opts.Acks.Acknowledged(answersHTTP(domain))
		for i := 0; i < want; i++ {
			edges = append(edges, Edge{})
		}
		lookups, _ = s.opts.Acks.Acknowledged(lookupOnly(domain))
		known = true
	}
	var out []apiv1.CertificateCheck
	if !known {
		return []apiv1.CertificateCheck{{ID: "port80", Status: apiv1.ReadyWarning, Title: "Public port 80 must reach the edges",
			Detail: fmt.Sprintf(port80Help, domain)}}
	}
	if len(edges) == 0 && lookups > 0 {
		return []apiv1.CertificateCheck{{ID: "edges", Status: apiv1.ReadyBlocking, Title: "Only lookup servers without the edge role answer " + domain,
			Detail: domain + " is a zone hostname. HTTP-01 challenges are answered on the edge's plain HTTP listener, which these servers do not run.",
			Fix:    "Choose DNS-01 for " + domain + ", or have the zone answered by servers that run both the edge and lookup roles."}}
	}
	if len(edges) == 0 {
		return []apiv1.CertificateCheck{{ID: "edges", Status: apiv1.ReadyBlocking, Title: "No online edge serves " + domain + " on its HTTP listener",
			Detail: "HTTP-01 challenges are answered by the edges that serve the domain over HTTP. " + fmt.Sprintf(port80Help, domain),
			Fix:    "Publish a service for " + domain + " with the HTTP listener (Delivery > Services) on online edges, or choose DNS-01."}}
	}
	if lookups > 0 {
		out = append(out, apiv1.CertificateCheck{ID: "lookups", Status: apiv1.ReadyWarning,
			Title:  fmt.Sprintf("%d server(s) answering %s cannot answer HTTP-01", lookups, domain),
			Detail: "They run lookup without the edge role. Validation fails whenever DNS sends the CA to one of them.",
			Fix:    "Choose DNS-01 for " + domain + ", or point its DNS only at servers that run both the edge and lookup roles."})
	}
	dialed := 0
	var at80, other, none []string
	for _, e := range edges {
		if e.Mode == apiv1.ReachControllerDials {
			dialed++
		}
		switch _, port, err := net.SplitHostPort(e.PublicHTTP); {
		case e.PublicHTTP == "" || err != nil:
			none = append(none, e.NodeID)
		case port == "80":
			at80 = append(at80, e.NodeID)
		default:
			other = append(other, e.NodeID+" ("+e.PublicHTTP+")")
		}
	}
	via := ""
	if dialed > 0 {
		via = fmt.Sprintf(" (%d dialed by the controller: challenges travel over the connection it opens)", dialed)
	}
	out = append(out, apiv1.CertificateCheck{ID: "edges", Status: apiv1.ReadyOK,
		Title:  fmt.Sprintf("%d online edge(s) serve %s over HTTP", len(edges), domain),
		Detail: "Each gets the challenge in its snapshot over its control connection" + via + "; issuance waits until they applied it."})
	switch {
	case len(other) > 0:
		out = append(out, apiv1.CertificateCheck{ID: "port80", Status: apiv1.ReadyWarning, Title: "Some edges are published on a port other than 80",
			Detail: "Public HTTP addresses: " + strings.Join(other, ", ") + ". " + fmt.Sprintf(port80Help, domain),
			Fix:    "Forward public port 80 to edge.listen and record host:80 as the edge's public HTTP address (Servers > Reachability), or choose DNS-01."})
	case len(none) > 0 && len(at80) == 0:
		out = append(out, apiv1.CertificateCheck{ID: "port80", Status: apiv1.ReadyWarning, Title: "Public port 80 is not confirmed for these edges",
			Detail: fmt.Sprintf(port80Help, domain),
			Fix:    "Once port 80 is forwarded, record host:80 as each edge's public HTTP address (Servers > Reachability); or choose DNS-01, which needs no inbound port."})
	case len(none) > 0:
		out = append(out, apiv1.CertificateCheck{ID: "port80", Status: apiv1.ReadyWarning,
			Title:  fmt.Sprintf("%d edge(s) reachable on public port 80, %d without a recorded public address", len(at80), len(none)),
			Detail: fmt.Sprintf(port80Help, domain)})
	default:
		out = append(out, apiv1.CertificateCheck{ID: "port80", Status: apiv1.ReadyOK, Title: "Every edge is reachable on public port 80",
			Detail: fmt.Sprintf(port80Help, domain)})
	}
	return out
}

// CertificateReadiness returns the readiness of managed certificate c.
func (s *Service) CertificateReadiness(ctx context.Context, c apiv1.Certificate) apiv1.CertificateReadiness {
	r := s.Readiness(ctx, c.Domains, c.Challenges)
	r.CertificateID, r.Name = c.ID, c.Name
	return r
}

// checkProviders makes sure every DNS provider c's challenges name exists
// (in the writer's transaction).
func checkProviders(r *store.ReadTx, c *apiv1.Certificate) error {
	for i, ch := range c.Challenges {
		if ch.Type != apiv1.ChallengeDNS01 {
			continue
		}
		if _, err := r.Get(apiv1.ResourceDNSProvider, ch.DNSProviderID); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "DNS provider %s does not exist", ch.DNSProviderID).
					WithField(fmt.Sprintf("challenges[%d].dns_provider_id", i))
			}
			return err
		}
	}
	return nil
}
