package gcp

import (
	"context"
	"net/http"
	"net/url"

	"eridian/internal/cloud"
)

// Card PD2: the controller pins a new server's SSH host key from what it
// printed on its serial console, and removes the startup script (which
// holds the server's one-time bootstrap credential) once installed.

var (
	_ cloud.HostKeyReader    = (*Provider)(nil)
	_ cloud.BootstrapClearer = (*Provider)(nil)
)

// HostKeys reads serial port 1 (compute.instances.getSerialPortOutput)
// and returns the fingerprints between the host key markers; nil while
// the server has not printed them.
func (p *Provider) HostKeys(ctx context.Context, cred cloud.Credential, zone, name string) ([]string, error) {
	a, err := p.account(cred)
	if err != nil {
		return nil, err
	}
	if !zoneRe.MatchString(zone) || !nameRe.MatchString(name) {
		return nil, invalid("instance_id", "gcp: %q in %q is not an instance", name, zone)
	}
	var out struct {
		Contents string `json:"contents"`
	}
	q := url.Values{"port": {"1"}}
	err = p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/zones/"+zone+"/instances/"+name+"/serialPort", q, nil, &out)
	if err != nil {
		return nil, classify(err)
	}
	return cloud.ParseHostKeys(out.Contents), nil
}

// ClearBootstrap removes the startup script from the instance metadata
// (compute.instances.setMetadata); an instance that no longer exists or
// has none succeeds.
func (p *Provider) ClearBootstrap(ctx context.Context, cred cloud.Credential, zone, name string) error {
	a, err := p.account(cred)
	if err != nil {
		return err
	}
	if !zoneRe.MatchString(zone) || !nameRe.MatchString(name) {
		return invalid("instance_id", "gcp: %q in %q is not an instance", name, zone)
	}
	inst, err := p.get(ctx, a, zone, name)
	if err != nil {
		return classify(err)
	}
	if inst == nil {
		return nil
	}
	md := metadata{Fingerprint: inst.Metadata.Fingerprint, Items: []metadataItem{}}
	removed := false
	for _, it := range inst.Metadata.Items {
		if it.Key == "startup-script" || it.Key == "windows-startup-script-ps1" {
			removed = true
			continue
		}
		md.Items = append(md.Items, it)
	}
	if !removed {
		return nil
	}
	var op operation
	if err := p.c.do(ctx, a, "compute", http.MethodPost, "projects/"+a.project+"/zones/"+zone+"/instances/"+name+"/setMetadata", nil, md, &op); err != nil {
		return classify(err)
	}
	if err := p.wait(ctx, a, zone, op); err != nil && err != errOpRunning {
		return classify(err)
	}
	p.log.Info("gcp: removed the bootstrap startup script", "instance", name, "zone", zone)
	return nil
}
