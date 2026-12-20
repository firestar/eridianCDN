package setup

import (
	"net"
	"net/url"
	"regexp"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

// hostRe accepts DNS names and IP literals only, so a forged Host header
// cannot smuggle shell syntax into the copyable commands.
var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?$|^[0-9A-Fa-f:.]{2,45}$`)

// tokenRe is the invitation token alphabet (enroll.Token.String).
var tokenRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,512}$`)

// listen returns node_listen and public_url in effect (card ST5: they
// may change at run time).
func (s *Service) listen() (nodeListen, publicURL string) {
	if s.opts.Live != nil {
		return s.opts.Live()
	}
	return s.opts.NodeListen, s.opts.PublicURL
}

// controllerURL suggests the https node-listener URL other hosts should
// use: node_listen's host when it is a specific address, else public_url's
// host, else the host the console was opened with.
func (s *Service) controllerURL(reqHost string) string {
	nodeListen, publicURL := s.listen()
	if nodeListen == "" {
		return ""
	}
	h, port, err := net.SplitHostPort(nodeListen)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(h)
	if h != "" && (ip == nil || !ip.IsUnspecified()) {
		return "https://" + net.JoinHostPort(h, port)
	}
	name := ""
	if u, err := url.Parse(publicURL); err == nil {
		name = u.Hostname()
	}
	if name == "" {
		name = trimHost(reqHost)
	}
	if !hostRe.MatchString(name) {
		name = "127.0.0.1"
	}
	return "https://" + net.JoinHostPort(name, port)
}

const (
	winExe = `& 'C:\Program Files\Eridian\eridian.exe'`
	winLog = `C:\ProgramData\Eridian\logs\eridian.log`
	// cliEnvEnrollToken mirrors cli.EnvEnrollToken; kept local so setup
	// does not depend on the cli package.
	cliEnvEnrollToken = "ERIDIAN_ENROLL_TOKEN"
)

// commands returns the copyable CLI commands for w. token is the
// invitation token or apiv1.SetupTokenPlaceholder.
func commands(w *apiv1.SetupWizard, token string) []apiv1.SetupCommand {
	if token != apiv1.SetupTokenPlaceholder && !tokenRe.MatchString(token) {
		token = apiv1.SetupTokenPlaceholder
	}
	tok := "'" + token + "'"
	// The token travels in ERIDIAN_ENROLL_TOKEN, never as --token, per
	// the operator guide. The pasted line can still reach shell history
	// (and sudo's argv); --token-file avoids both.
	linuxEnroll := func(flags string) string {
		return "sudo -u eridian env " + cliEnvEnrollToken + "=" + tok + " eridian enroll" + flags
	}
	winEnroll := func(flags string) string {
		return "$env:" + cliEnvEnrollToken + "=" + tok + "; " + winExe + " enroll" + flags + "; Remove-Item Env:" + cliEnvEnrollToken
	}
	cu := w.ControllerURL
	if cu == "" {
		cu = "https://<controller>:7404"
	}
	var out []apiv1.SetupCommand
	add := func(id, purpose, platform, title, cmd string) {
		out = append(out, apiv1.SetupCommand{ID: id, Purpose: purpose, Platform: platform, Title: title, Command: cmd})
	}
	if w.NodeListener {
		add("linux-install", "enroll", "linux", "Install the package as an agent (Debian/Ubuntu; use dnf for .rpm)",
			"sudo ERIDIAN_ROLES=agent ERIDIAN_CONTROLLER_URL="+cu+" ERIDIAN_NO_START=1 apt-get install -y ./eridian_"+buildinfo.Version()+"_$(dpkg --print-architecture).deb")
		add("linux-enroll", "enroll", "linux", "Enroll with the invitation (runs as the service user)",
			linuxEnroll(""))
		add("linux-start", "enroll", "linux", "Start the agent; it collects its certificate after approval",
			"sudo systemctl start eridian")
		add("windows-install", "enroll", "windows", "Install the MSI as an agent (PowerShell as Administrator)",
			"msiexec /i Eridian-Node-"+buildinfo.Version()+"-x64.msi /qn /l*v install.log ROLES=agent CONTROLLER_URL="+cu+" START_SERVICE=0")
		add("windows-enroll", "enroll", "windows", "Enroll with the invitation",
			winEnroll(""))
		add("windows-start", "enroll", "windows", "Start the agent service",
			winExe+" service start")
	}
	add("linux-identity", "validate", "linux", "Print this server's key fingerprint; it must equal the one you approve",
		"sudo -u eridian eridian identity")
	add("linux-status", "validate", "linux", "Show enrollment, certificate and control-stream state",
		"sudo -u eridian eridian node status")
	add("linux-logs", "validate", "linux", "Recent agent log",
		"sudo journalctl -u eridian -n 50 --no-pager")
	add("windows-identity", "validate", "windows", "Print this server's key fingerprint",
		winExe+" identity")
	add("windows-status", "validate", "windows", "Show enrollment, certificate and control-stream state",
		winExe+" node status")
	add("windows-logs", "validate", "windows", "Recent agent log",
		"Get-Content '"+winLog+"' -Tail 50")
	add("setup-url", "recovery", "linux", "Print the console address again (on the controller)",
		"sudo eridian setup-url")
	add("config-validate", "recovery", "linux", "Check a configuration file and list every problem",
		"sudo eridian config validate")
	add("linux-reenroll", "recovery", "linux", "Discard a revoked, cloned or foreign identity and enroll again (new invitation)",
		linuxEnroll(" --force"))
	add("windows-reenroll", "recovery", "windows", "Discard a stale identity and enroll again (new invitation)",
		winEnroll(" --force"))
	return out
}
