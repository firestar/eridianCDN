package cloud

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Provisioning readiness (v28, GET /api/v1/cloud-providers "readiness"):
// what a new cloud server needs from this controller to enroll. Nothing
// here resolves DNS or opens connections; names are classified by their
// form only, so a public name that resolves to a private address is
// reported as public.

// DefaultNodePort is the default controller.node_listen port.
const DefaultNodePort = 7404

// readinessDoc is the operator guide section the fixes point at.
const readinessDoc = "docs/operator-guide.md#cloud-provisioning-readiness"

// packagePlatforms are the first-boot package platforms new servers may
// need (Linux amd64/arm64, Windows x64).
var packagePlatforms = []struct{ OS, Arch, Format string }{
	{"linux", "amd64", "deb"}, {"linux", "amd64", "rpm"},
	{"linux", "arm64", "deb"}, {"linux", "arm64", "rpm"},
	{"windows", "amd64", "msi"},
}

// localSuffixes are DNS suffixes that only resolve inside a site.
var localSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home", ".home.arpa", ".localdomain", ".intranet", ".corp", ".private"}

var sharedAddress = netip.MustParsePrefix("100.64.0.0/10")

// ClassifyCallback says whether clouds can reach the callback URL's host:
// public, or private with a reason (loopback, private_network, link_local,
// shared_address, local_name, single_label, unspecified, invalid).
func ClassifyCallback(raw string) (reach, reason string, port int) {
	if raw == "" {
		return apiv1.CallbackUnset, "", DefaultNodePort
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return apiv1.CallbackPrivate, "invalid", DefaultNodePort
	}
	port = 443
	if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 {
		port = p
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		switch {
		case ip.IsLoopback():
			return apiv1.CallbackPrivate, "loopback", port
		case ip.IsPrivate():
			return apiv1.CallbackPrivate, "private_network", port
		case ip.IsLinkLocalUnicast():
			return apiv1.CallbackPrivate, "link_local", port
		case sharedAddress.Contains(ip):
			return apiv1.CallbackPrivate, "shared_address", port
		case ip.IsUnspecified() || ip.IsMulticast():
			return apiv1.CallbackPrivate, "unspecified", port
		}
		return apiv1.CallbackPublic, "", port
	}
	if host == "localhost" {
		return apiv1.CallbackPrivate, "loopback", port
	}
	for _, s := range localSuffixes {
		if strings.HasSuffix(host, s) {
			return apiv1.CallbackPrivate, "local_name", port
		}
	}
	if !strings.Contains(host, ".") {
		return apiv1.CallbackPrivate, "single_label", port
	}
	return apiv1.CallbackPublic, "", port
}

var reasonText = map[string]string{
	"loopback":        "a loopback address only this machine can reach",
	"private_network": "a private (RFC 1918 or unique local) address that clouds cannot route to",
	"link_local":      "a link-local address that only works on the same network segment",
	"shared_address":  "a carrier-grade NAT (100.64.0.0/10) address that clouds cannot route to",
	"local_name":      "a local DNS name (.local, .internal, .lan ...) that clouds cannot resolve",
	"single_label":    "a single-label host name that only resolves on the local network",
	"unspecified":     "not a unicast address",
	"invalid":         "not a valid URL",
}

// Readiness reports what new cloud servers need from this controller.
func (s *Service) Readiness() apiv1.CloudReadiness {
	cb := s.conf().CallbackURL
	r := apiv1.CloudReadiness{Schema: apiv1.SchemaCloudReadiness, CallbackURL: cb, CallbackSet: cb != ""}
	r.CallbackReachability, r.CallbackReason, r.NodePort = ClassifyCallback(cb)
	// Runtime settings (card ST2): changed in Settings > Cloud provisioning
	// or with eridian_settings_set; no restart. ConfigKey keeps the file
	// key that seeds it (CS1 API compatibility).
	const cbKey, cbSetting = "controller.cloud.callback_url", "cloud.callback_url"
	switch r.CallbackReachability {
	case apiv1.CallbackUnset:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "callback_url", Status: apiv1.ReadyBlocking,
			Title:     "Callback URL is not set",
			Detail:    "New servers enroll through the controller node listener at this URL; provisioning is refused without it.",
			Fix:       "Set the callback URL in Settings > Cloud provisioning to the https URL of the controller node listener as reachable from the cloud (for example https://ctl.example.com:7404). It applies at once.",
			ConfigKey: cbKey, SettingKey: cbSetting, Doc: readinessDoc})
	default:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "callback_url", Status: apiv1.ReadyOK,
			Title: "Callback URL is set", Detail: cb, ConfigKey: cbKey, SettingKey: cbSetting, Doc: readinessDoc})
		if r.CallbackReachability == apiv1.CallbackPrivate {
			r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "callback_reachable", Status: apiv1.ReadyWarning,
				Title:     "Clouds probably cannot reach the callback URL",
				Detail:    fmt.Sprintf("%s is %s. New servers would boot but never enroll.", hostOf(cb), reasonText[r.CallbackReason]),
				Fix:       "Use a public DNS name or address for the callback URL (port forward or a reverse proxy that passes TLS through to the controller node listener), or a VPN/peering that routes the cloud network to the controller.",
				ConfigKey: cbKey, SettingKey: cbSetting, Doc: readinessDoc})
		} else {
			r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "callback_reachable", Status: apiv1.ReadyOK,
				Title:  "Callback URL looks public",
				Detail: "Checked by its form only; make sure the name resolves to an address the clouds can reach.", ConfigKey: cbKey, SettingKey: cbSetting, Doc: readinessDoc})
		}
	}
	r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "node_port", Status: apiv1.ReadyOK,
		Title:     fmt.Sprintf("Controller node port %d must be reachable from the cloud", r.NodePort),
		Detail:    "Allow inbound TCP from the cloud networks (or the whole internet) to the controller node listener on this port; firewalls and NAT in front of the controller must forward it. Content traffic never uses it.",
		Fix:       "Open the port in the controller host firewall and any network firewall or port forward in front of it.",
		ConfigKey: "controller.node_listen", Doc: readinessDoc})

	have := map[string]bool{}
	for _, p := range s.packages() {
		have[p.OS+"/"+p.Arch+"/"+p.Format] = true
	}
	var missing []string
	for _, pl := range packagePlatforms {
		ok := have[pl.OS+"/"+pl.Arch+"/"+pl.Format]
		r.Packages = append(r.Packages, apiv1.CloudPackageAvailability{OS: pl.OS, Arch: pl.Arch, Format: pl.Format, Available: ok})
		if !ok {
			missing = append(missing, pl.OS+" "+pl.Arch+" "+pl.Format)
		}
	}
	const pkKey, pkSetting = "controller.cloud.packages", "cloud.packages"
	switch {
	case len(missing) == 0:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyOK,
			Title: "First-boot packages are available for every platform", ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	case len(missing) == len(packagePlatforms):
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyWarning,
			Title:     "No first-boot packages are available",
			Detail:    "Only images with Eridian preinstalled (your own images tagged or labelled eridian-image) can be provisioned; public images are refused. " + s.feedStatus(),
			Fix:       "Add release signing keys in Settings > Cloud provisioning so packages are offered from the signed release feed, add custom packages there (os, arch, https url of the .deb/.rpm/.msi, sha256), or build images with Eridian preinstalled.",
			ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	default:
		r.Checks = append(r.Checks, apiv1.CloudReadinessCheck{ID: "packages", Status: apiv1.ReadyWarning,
			Title:  "Some first-boot packages are missing",
			Detail: "Not available: " + strings.Join(missing, ", ") + ". Public images of those platforms are refused. " + s.feedStatus(),
			Fix:    "Add the missing platforms as custom packages in Settings > Cloud provisioning.", ConfigKey: pkKey, SettingKey: pkSetting, Doc: readinessDoc})
	}
	r.Ready = true
	for _, c := range r.Checks {
		if c.Status == apiv1.ReadyBlocking {
			r.Ready = false
		}
	}
	return r
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "The callback URL"
	}
	return net.JoinHostPort(u.Hostname(), cmpPort(u.Port()))
}

func cmpPort(p string) string {
	if p == "" {
		return "443"
	}
	return p
}

// packageFor reports whether a first-boot package can install Eridian on
// img (with size's architecture when the image has none). Linux servers
// pick deb or rpm on the instance, so either counts unless the image says
// which format its OS installs (CloudOption.PackageFormat, catalog v2).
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
