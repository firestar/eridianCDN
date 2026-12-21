package cloud

import (
	"fmt"
	"strings"

	apiv1 "eridian/api/v1"
)

// Provisioning readiness (v28; reworked by card PD2, v37), GET
// /api/v1/cloud-providers "readiness": what this controller needs to
// provision servers without anything connecting to it. It never blocks:
// the egress probe and the package checks run in the background and
// readiness reports their last result.

// readinessDoc is the operator guide section the fixes point at.
const readinessDoc = "docs/operator-guide.md#cloud-provisioning-readiness"

// packagePlatforms are the package platforms new servers may need
// (Linux amd64/arm64, Windows x64).
var packagePlatforms = []struct{ OS, Arch, Format string }{
	{"linux", "amd64", "deb"}, {"linux", "amd64", "rpm"},
	{"linux", "arm64", "deb"}, {"linux", "arm64", "rpm"},
	{"windows", "amd64", "msi"},
}

// Readiness reports what new cloud servers need from this controller.
func (s *Service) Readiness() apiv1.CloudReadiness {
	r := apiv1.CloudReadiness{Schema: apiv1.SchemaCloudReadiness, ControlPort: s.controlPort(), Egress: s.Egress()}
	const egKey, probeKey = "cloud.egress_addresses", "cloud.egress_probe_url"
	e := r.Egress
	switch {
	case len(e.Addresses) == 0:
		detail := "New servers open SSH/WinRM and their control listener only to the controller's egress address, so provisioning is refused until it is known."
		if e.Error != "" {
			detail += " The last probe failed: " + e.Error + "."
		} else if e.ProbeURL != "" {
			detail += " Detection is running."
		}
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "egress", Status: apiv1.ReadyBlocking,
			Title: "The controller's egress address is unknown", Detail: detail,
			Fix:        "Set the egress addresses in Settings > Cloud provisioning (the public IP your network's outbound traffic leaves from), or an egress probe URL the controller can reach.",
			SettingKey: egKey, Doc: readinessDoc})
	default:
		how := "set in cloud.egress_addresses"
		if e.Source == apiv1.EgressDetected {
			how = "detected by " + e.ProbeURL
		}
		st, title := apiv1.ReadyOK, "Controller egress: "+strings.Join(e.Addresses, ", ")
		detail := "New servers accept SSH/WinRM and the control listener only from here (" + how + ")."
		key := egKey
		if e.Source == apiv1.EgressDetected {
			key = probeKey
		}
		for _, a := range e.Addresses {
			if p, err := apiv1.ParseEgressAddress(a); err == nil && !apiv1.PublicPrefix(p) {
				st = apiv1.ReadyWarning
				detail += " " + a + " is not a public address: servers in a cloud see the controller's NAT address instead, unless they share its network over a VPN."
			}
		}
		if e.Source == apiv1.EgressSetting && e.Detected != "" && !strings.Contains(strings.Join(e.Addresses, ","), e.Detected) {
			st = apiv1.ReadyWarning
			detail += fmt.Sprintf(" The probe sees %s, which the setting does not include.", e.Detected)
		}
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "egress", Status: st, Title: title, Detail: detail, SettingKey: key, Doc: readinessDoc})
	}
	if err := s.requireInstaller(); err != nil {
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "installer", Status: apiv1.ReadyBlocking,
			Title: "This controller cannot install new servers", Detail: errorMessage(err), Doc: readinessDoc})
	}

	pkgs := s.packages()
	var missing, unreachable []string
	for _, pl := range packagePlatforms {
		a := apiv1.CloudPackageAvailability{OS: pl.OS, Arch: pl.Arch, Format: pl.Format, State: apiv1.PackageMissing}
		for _, p := range pkgs {
			if p.OS == pl.OS && p.Arch == pl.Arch && p.Format == pl.Format {
				c := s.packageState(p)
				a.Available, a.State, a.Detail = true, c.state, c.detail
				a.Source, a.URL, a.SHA256 = p.Source, p.URL, p.SHA256
				if c.state == apiv1.PackageUnreachable {
					unreachable = append(unreachable, pl.OS+" "+pl.Arch+" "+pl.Format)
				}
				break
			}
		}
		if !a.Available {
			missing = append(missing, pl.OS+" "+pl.Arch+" "+pl.Format)
		}
		r.Packages = append(r.Packages, a)
	}
	const pkKey, pkSetting = "controller.cloud.packages", "cloud.packages"
	switch {
	case len(missing) == len(packagePlatforms):
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyWarning,
			Title:     "The controller has no packages to install",
			Detail:    "Only images with Eridian preinstalled (your own images tagged or labelled eridian-image) can be provisioned; public images are refused. " + s.feedStatus(),
			Fix:       "Add release signing keys in Settings > Cloud provisioning so packages are offered from the signed release feed, add custom packages there (os, arch, https url of the .deb/.rpm/.msi, sha256), or build images with Eridian preinstalled.",
			ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	case len(unreachable) > 0:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyWarning,
			Title:  "Some packages cannot be fetched by the controller",
			Detail: "Not reachable: " + strings.Join(unreachable, ", ") + ". The controller downloads each package itself (servers never do); provisioning those platforms fails until it can.",
			Fix:    "Check the controller's outbound access to the package URLs, or replace the entries in Settings > Cloud provisioning.", ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	case len(missing) > 0:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyWarning,
			Title:  "Some packages are missing",
			Detail: "Not available: " + strings.Join(missing, ", ") + ". Public images of those platforms are refused. " + s.feedStatus(),
			Fix:    "Add the missing platforms as custom packages in Settings > Cloud provisioning.", ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	default:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyOK,
			Title:  "Packages are available for every platform",
			Detail: "The controller downloads each once, verifies its sha256 and copies it to new servers over SSH/WinRM.", ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	}

	src := "the controller's egress address"
	if len(e.Addresses) > 0 {
		src = strings.Join(e.Addresses, ", ")
	}
	r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "firewall", Status: apiv1.ReadyOK,
		Title: "Managed firewall: the controller dials in, nothing dials the controller",
		Detail: fmt.Sprintf("New servers open SSH %d (Linux) or WinRM %d (Windows) and the node control listener %d only to %s; "+
			"the role ports 7401 (agent, and lookup peer listener), 7402 (lookup) and 7403 (edge) to everyone; 80/443 on edges when requested. "+
			"Nothing needs to reach the controller: no inbound port or port forward.", SSHPort, WinRMPort, s.controlPort(), src),
		Doc: readinessDoc})

	r.Ready = true
	for _, c := range r.Checks {
		if c.Status == apiv1.ReadyBlocking {
			r.Ready = false
		}
	}
	return r
}

// packageFor reports whether a package can install Eridian on img (with
// size's architecture when the image has none). Linux servers pick deb or
// rpm on the instance, so either counts unless the image says which
// format its OS installs (CloudOption.PackageFormat, catalog v2).
func (s *Service) packageFor(img apiv1.CloudOption, size apiv1.CloudSize) (platOS, arch string, ok bool) {
	platOS, arch = img.OS, img.Arch
	if platOS == "" {
		platOS = "linux"
	}
	if arch == "" {
		arch = size.Arch
	}
	for _, p := range s.packages() {
		if p.OS == platOS && (arch == "" || p.Arch == arch) && (img.PackageFormat == "" || p.Format == img.PackageFormat) {
			return platOS, arch, true
		}
	}
	return platOS, arch, false
}
