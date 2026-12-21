package setup

import (
	"net"
	"net/url"
	"regexp"
	"strconv"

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
//
// Card PD4: enroll commands come in two sets. Location lan: the server
// connects to the controller's node listener with an invitation (the LAN
// controller URL). Location elsewhere: the server gets a control listener
// pinned to the cluster CA and the controller dials it; these commands
// never carry a controller URL or an invitation token.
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
	pin := w.CAPin
	if !pinRe.MatchString(pin) {
		pin = "<cluster-ca-fingerprint>"
	}
	var out []apiv1.SetupCommand
	add := func(id, purpose, platform string, loc apiv1.SetupLocation, title, cmd string) {
		out = append(out, apiv1.SetupCommand{ID: id, Purpose: purpose, Platform: platform, Location: loc, Title: title, Command: cmd})
	}
	lan, away := apiv1.SetupOnLAN, apiv1.SetupElsewhere
	if w.NodeListener {
		add("linux-install", "enroll", "linux", lan, "Install the package as an agent (Debian/Ubuntu; use dnf for .rpm)",
			"sudo ERIDIAN_ROLES=agent ERIDIAN_CONTROLLER_URL="+cu+" ERIDIAN_NO_START=1 apt-get install -y ./eridian_"+buildinfo.Version()+"_$(dpkg --print-architecture).deb")
		add("linux-enroll", "enroll", "linux", lan, "Enroll with the invitation (runs as the service user)",
			linuxEnroll(""))
		add("linux-start", "enroll", "linux", lan, "Start the agent; it collects its certificate after approval",
			"sudo systemctl start eridian")
		add("windows-install", "enroll", "windows", lan, "Install the MSI as an agent (PowerShell as Administrator)",
			"msiexec /i Eridian-Node-"+buildinfo.Version()+"-x64.msi /qn /l*v install.log ROLES=agent CONTROLLER_URL="+cu+" START_SERVICE=0")
		add("windows-enroll", "enroll", "windows", lan, "Enroll with the invitation",
			winEnroll(""))
		add("windows-start", "enroll", "windows", lan, "Start the agent service",
			winExe+" service start")
	}
	// Elsewhere: no node listener needed, nothing dials the controller.
	add("linux-install-elsewhere", "enroll", "linux", away, "Install the package as an agent with a control listener the controller dials (Debian/Ubuntu; use dnf for .rpm)",
		"sudo ERIDIAN_ROLES=agent ERIDIAN_CONTROL_LISTEN=:"+controlPort+" ERIDIAN_CONTROLLER_CA="+pin+" apt-get install -y ./eridian_"+buildinfo.Version()+"_$(dpkg --print-architecture).deb")
	add("linux-identity-elsewhere", "enroll", "linux", away, "Print the server's key fingerprint; enter it below with the server's address and port "+controlPort,
		"sudo -u eridian eridian identity")
	add("windows-install-elsewhere", "enroll", "windows", away, "Install the MSI as an agent with a control listener the controller dials (PowerShell as Administrator)",
		"msiexec /i Eridian-Node-"+buildinfo.Version()+"-x64.msi /qn /l*v install.log ROLES=agent CONTROL_LISTEN=:"+controlPort+" CONTROLLER_CA="+pin)
	add("windows-identity-elsewhere", "enroll", "windows", away, "Print the server's key fingerprint; enter it below with the server's address and port "+controlPort,
		winExe+" identity")
	add("linux-identity", "validate", "linux", "", "Print this server's key fingerprint; it must equal the one you approve",
		"sudo -u eridian eridian identity")
	add("linux-status", "validate", "linux", "", "Show enrollment, certificate and control-stream state",
		"sudo -u eridian eridian node status")
	add("linux-logs", "validate", "linux", "", "Recent agent log",
		"sudo journalctl -u eridian -n 50 --no-pager")
	add("windows-identity", "validate", "windows", "", "Print this server's key fingerprint",
		winExe+" identity")
	add("windows-status", "validate", "windows", "", "Show enrollment, certificate and control-stream state",
		winExe+" node status")
	add("windows-logs", "validate", "windows", "", "Recent agent log",
		"Get-Content '"+winLog+"' -Tail 50")
	add("setup-url", "recovery", "linux", "", "Print the console address again (on the controller)",
		"sudo eridian setup-url")
	add("config-validate", "recovery", "linux", "", "Check a configuration file and list every problem",
		"sudo eridian config validate")
	add("linux-reenroll", "recovery", "linux", lan, "Discard a revoked, cloned or foreign identity and enroll again (new invitation; LAN servers)",
		linuxEnroll(" --force"))
	add("windows-reenroll", "recovery", "windows", lan, "Discard a stale identity and enroll again (new invitation; LAN servers)",
		winEnroll(" --force"))
	return out
}

// controlPort is the control listener port the elsewhere commands use.
var controlPort = strconv.Itoa(apiv1.DefaultControlPort)

// pinRe is a cluster CA fingerprint.
var pinRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
