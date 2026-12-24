package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/config"
)

// CloudInstaller brings new cloud servers up for the provisioning engine
// (card PD2) with the same SSH and WinRM drivers remote enrollment uses:
// the engine hands it a server's address, its pinned identity and its
// one-time bootstrap credential; it copies a package from the
// controller's package store, installs it with a node control listener
// pinned to the cluster CA and reports the node key. Nothing on the server
// connects to the controller.
type CloudInstaller struct {
	Log *slog.Logger
	// Dial overrides TCP dialing (tests).
	Dial func(ctx context.Context, addr string) (net.Conn, error)
}

var _ cloud.Installer = (*CloudInstaller)(nil)

func (c *CloudInstaller) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (c *CloudInstaller) dial(ctx context.Context, addr string) (net.Conn, error) {
	if c.Dial != nil {
		return c.Dial(ctx, addr)
	}
	return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
}

// errProbed ends a probe handshake once the host key was seen.
var errProbed = errors.New("eridian: host key probed")

// Probe dials t.Address and returns the identity the server presents:
// the SSH host key fingerprint (SHA256:...) or the WinRM certificate pin
// (sha256:<hex>). It never authenticates.
func (c *CloudInstaller) Probe(ctx context.Context, t cloud.InstallTarget) (string, error) {
	conn, err := c.dial(ctx, t.Address)
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot reach "+t.Address)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if t.Transport == cloud.TransportWinRM {
		tc := tls.Client(conn, &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}) // pinned by the caller
		if err := tc.HandshakeContext(ctx); err != nil {
			return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "TLS handshake with "+t.Address+" failed")
		}
		certs := tc.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			return "", apiv1.NewError(apiv1.CodeUnavailable, t.Address+" sent no certificate")
		}
		return certPin(certs[0].Raw), nil
	}
	var seen string
	cfg := &ssh.ClientConfig{User: cloud.BootstrapUser, Timeout: 20 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = ssh.FingerprintSHA256(key)
			return errProbed
		}}
	_, _, _, err = ssh.NewClientConn(conn, t.Address, cfg)
	if seen != "" {
		return seen, nil
	}
	if err == nil {
		err = errors.New("no host key")
	}
	return "", apiv1.Wrap(apiv1.CodeUnavailable, err, "SSH handshake with "+t.Address+" failed")
}

// session builds a driver session for t with the bootstrap credential.
func (c *CloudInstaller) session(t cloud.InstallTarget, req *cloud.InstallRequest) *session {
	rt := &config.RemoteTarget{Name: "cloud", Transport: apiv1.RemoteSSH, Address: t.Address, HostKey: t.HostKey, Become: "sudo"}
	cred := &config.RemoteCredential{Name: "cloud-bootstrap", Kind: config.CredSSHKey, User: t.User, KeyPEM: string(t.SSHKey)}
	if t.Transport == cloud.TransportWinRM {
		rt.Transport, rt.Become = apiv1.RemoteWinRM, ""
		cred = &config.RemoteCredential{Name: "cloud-bootstrap", Kind: config.CredWinRMBasic, User: t.User, Password: t.Password}
	}
	s := &session{Target: rt, Cred: cred, Now: time.Now, Log: c.log().With("address", t.Address),
		Progress: func(apiv1.RemoteState, string) error { return nil }, Verified: func(string) {}}
	if req != nil {
		s.Name, s.Roles, s.ControlListen, s.ControllerCA = req.Name, req.Roles, req.ControlListen, req.ControllerCA
		if req.Progress != nil {
			s.Progress = func(_ apiv1.RemoteState, step string) error { req.Progress(step); return nil }
		}
	}
	return s
}

// asCloudError maps the drivers' pin mismatch to the engine's.
func asCloudError(err error, want string) error {
	var hk *hostKeyMismatch
	if errors.As(err, &hk) {
		return cloud.Permanent(&cloud.HostKeyMismatch{Got: hk.got, Want: want})
	}
	if isPermanent(err) {
		return cloud.Permanent(err)
	}
	return err
}

// Commands of the cloud install (Linux).
const (
	sshPlatform = `uname -sm; if command -v dpkg >/dev/null 2>&1; then echo deb; else echo rpm; fi; if [ -x /usr/bin/eridian ]; then echo preinstalled; fi`
	// sshConfigure configures a preinstalled Eridian (images tagged
	// eridian-image) with a control listener, prints its node key and
	// starts it. Arguments: control_listen controller_ca roles.
	sshConfigure = `# eridian:configure-linux
set -eu
control=$1 ca=$2 roles=$3
bin=/usr/bin/eridian conf=/etc/eridian/eridian.json
if [ ! -e "$conf" ]; then
	install -d -m 0750 /etc/eridian
	"$bin" config example --role "$roles" --control-listen "$control" --controller-ca "$ca" >"$conf.tmp"
	mv "$conf.tmp" "$conf"
	if getent group eridian >/dev/null 2>&1; then chgrp eridian /etc/eridian "$conf"; chmod 0640 "$conf"; fi
fi
fp=$("$bin" identity --config "$conf") || exit 66
echo "Node key fingerprint: $fp"
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	systemctl enable eridian.service >/dev/null 2>&1 || true
	systemctl restart eridian.service || { echo "eridian service failed to start" >&2; exit 67; }
fi
`
	// sshRevoke removes the bootstrap access: sudo rule, key, password
	// lock; the account itself is deleted once this session ended.
	sshRevoke = `# eridian:revoke-bootstrap
set -u
user=eridian-bootstrap
rm -f /etc/sudoers.d/eridian-bootstrap
home=$(getent passwd "$user" | cut -d: -f6)
[ -n "$home" ] && rm -f "$home/.ssh/authorized_keys"
usermod -L -e 1 "$user" >/dev/null 2>&1 || passwd -l "$user" >/dev/null 2>&1 || true
if command -v systemd-run >/dev/null 2>&1; then
	systemd-run --quiet --on-active=60 /bin/sh -c "pkill -u $user; userdel -r $user" >/dev/null 2>&1 || true
else
	(sleep 60; pkill -u "$user"; userdel -r "$user") >/dev/null 2>&1 &
fi
echo revoked
`
)

// winRevoke removes the bootstrap account at once and, a minute later
// (after this session), the WinRM HTTPS listener, Basic authentication
// and the firewall rule.
const winRevoke = psPrelude + `# eridian:revoke-bootstrap
$cleanup = 'Remove-NetFirewallRule -Name ''eridian-bootstrap-winrm'' -ErrorAction SilentlyContinue; ' +
  'Get-ChildItem WSMan:\localhost\Listener | Where-Object { $_.Keys -contains ''Transport=HTTPS'' } | Remove-Item -Recurse -Force; ' +
  'Set-Item -Path WSMan:\localhost\Service\Auth\Basic -Value $false; ' +
  'Unregister-ScheduledTask -TaskName ''eridian-bootstrap-cleanup'' -Confirm:$false'
$a = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument ('-NoProfile -NonInteractive -Command "' + $cleanup + '"')
$t = New-ScheduledTaskTrigger -Once -At (Get-Date).AddSeconds(60)
Register-ScheduledTask -TaskName 'eridian-bootstrap-cleanup' -Action $a -Trigger $t -User 'SYSTEM' -RunLevel Highest -Force | Out-Null
Remove-LocalUser -Name 'eridian-bootstrap' -ErrorAction SilentlyContinue
[Console]::Out.Write('revoked')
`

// install connects with the bootstrap credential (pinned identity),
// picks the package for the server's platform and package manager,
// installs it with a control listener and returns the node key (Install,
// webredirect.go, adds the open_web port redirect).
func (c *CloudInstaller) install(ctx context.Context, req cloud.InstallRequest) (cloud.InstallResult, error) {
	t := req.Target
	if t.Transport == cloud.TransportWinRM {
		return c.installWindows(ctx, req)
	}
	s := c.session(t, &req)
	d := &sshDriver{dial: c.dial}
	cl, err := d.connect(ctx, s)
	if err != nil {
		return cloud.InstallResult{}, asCloudError(err, t.HostKey)
	}
	so, _, code, err := sshExec(ctx, cl, sshPlatform, nil)
	if err != nil {
		cl.Close()
		return cloud.InstallResult{}, err
	}
	lines := strings.Split(strings.TrimSpace(so), "\n")
	plat, ok := platformFromUname(lines[0])
	if code != 0 || !ok || len(lines) < 2 {
		cl.Close()
		return cloud.InstallResult{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "unsupported server platform %q", strings.TrimSpace(lines[0])))
	}
	format := strings.TrimSpace(lines[1])
	preinstalled := len(lines) > 2 && strings.TrimSpace(lines[2]) == "preinstalled"
	res := cloud.InstallResult{Platform: plat}
	if preinstalled {
		defer cl.Close()
		if req.Progress != nil {
			req.Progress("Eridian is preinstalled; configuring its control listener")
		}
		so, se, code, err := sshExec(ctx, cl, "sudo -n sh -s -- "+strings.Join([]string{shQuote(req.ControlListen), shQuote(req.ControllerCA), shQuote(rolesArg(req.Roles))}, " "),
			strings.NewReader(sshConfigure))
		if err != nil {
			return res, err
		}
		if code != 0 {
			return res, asCloudError(installError(code, se), t.HostKey)
		}
		res.Fingerprint = reportedFingerprint(so)
		return res, nil
	}
	cl.Close()
	pkg, err := req.Package(ctx, plat, format)
	if err != nil {
		return res, err
	}
	s.Package = &signedPackage{Path: pkg.Path, Name: pkg.Name, SHA256: pkg.SHA256}
	s.Target.OS, s.Target.Arch = plat.OS, plat.Arch
	out, err := d.run(ctx, s)
	if err != nil {
		return res, asCloudError(err, t.HostKey)
	}
	res.Fingerprint = out.Fingerprint
	return res, nil
}

func (c *CloudInstaller) installWindows(ctx context.Context, req cloud.InstallRequest) (cloud.InstallResult, error) {
	s := c.session(req.Target, &req)
	plat := apiv1.Platform{OS: "windows", Arch: "amd64"}
	pkg, err := req.Package(ctx, plat, "msi")
	if err != nil {
		return cloud.InstallResult{}, err
	}
	s.Package = &signedPackage{Path: pkg.Path, Name: pkg.Name, SHA256: pkg.SHA256}
	s.Target.OS, s.Target.Arch = plat.OS, plat.Arch
	out, err := (&winrmDriver{}).run(ctx, s)
	if err != nil {
		return cloud.InstallResult{}, asCloudError(err, req.Target.HostKey)
	}
	return cloud.InstallResult{Fingerprint: out.Fingerprint, Platform: plat}, nil
}

// Revoke removes the bootstrap access from the server.
func (c *CloudInstaller) Revoke(ctx context.Context, t cloud.InstallTarget) error {
	s := c.session(t, nil)
	if t.Transport == cloud.TransportWinRM {
		cl := newWinRM(t.Address, apiv1.NormalizeFingerprint(t.HostKey), t.User, t.Password, func(string) {})
		defer cl.hc.CloseIdleConnections()
		shell, err := cl.createShell(ctx)
		if err != nil {
			return asCloudError(err, t.HostKey)
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.Background(), winCleanupTimeout)
			defer cancel()
			cl.deleteShell(cctx, shell)
		}()
		so, se, code, err := cl.exec(ctx, shell, psEncoded(winRevoke), nil)
		if err != nil {
			return err
		}
		if code != 0 || !strings.Contains(so, "revoked") {
			return apiv1.Errorf(apiv1.CodeUnavailable, "removing the bootstrap account failed: %s", lastLine(se))
		}
		return nil
	}
	cl, err := (&sshDriver{dial: c.dial}).connect(ctx, s)
	if err != nil {
		return asCloudError(err, t.HostKey)
	}
	defer cl.Close()
	so, se, code, err := sshExec(ctx, cl, "sudo -n sh -s", strings.NewReader(sshRevoke))
	if err != nil {
		return err
	}
	if code != 0 || !strings.Contains(so, "revoked") {
		return apiv1.Errorf(apiv1.CodeUnavailable, "removing the bootstrap user failed: %s", lastLine(se))
	}
	return nil
}

var _ cloud.HostKeyRotator = (*CloudInstaller)(nil)

// sshRotateHostKey replaces the controller-made ed25519 host key (v49)
// with one made on the server, reloads sshd (open sessions stay) and
// prints the new key's SHA256 fingerprint on the last line.
const sshRotateHostKey = `# eridian:rotate-host-key
set -eu
k=` + cloud.HostKeyFile + `
umask 077
rm -f "$k.new" "$k.new.pub"
ssh-keygen -q -t ed25519 -N '' -C '' -f "$k.new" </dev/null
mv -f "$k.new" "$k"
mv -f "$k.new.pub" "$k.pub"
chmod 0600 "$k"
chmod 0644 "$k.pub"
if command -v systemctl >/dev/null 2>&1; then
	systemctl reload ssh >/dev/null 2>&1 || systemctl reload sshd >/dev/null 2>&1 || systemctl restart ssh >/dev/null 2>&1 || systemctl restart sshd
else
	kill -HUP "$(cat /run/sshd.pid 2>/dev/null || cat /var/run/sshd.pid)"
fi
ssh-keygen -l -E sha256 -f "$k.pub" | awk '{print $2}'
`

// RotateHostKey implements cloud.HostKeyRotator over the SSH session
// pinned to t.HostKey.
func (c *CloudInstaller) RotateHostKey(ctx context.Context, t cloud.InstallTarget) (string, error) {
	if t.Transport == cloud.TransportWinRM {
		return "", cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "WinRM servers have no SSH host key to replace"))
	}
	cl, err := (&sshDriver{dial: c.dial}).connect(ctx, c.session(t, nil))
	if err != nil {
		return "", asCloudError(err, t.HostKey)
	}
	defer cl.Close()
	so, se, code, err := sshExec(ctx, cl, "sudo -n sh -s", strings.NewReader(sshRotateHostKey))
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", apiv1.Errorf(apiv1.CodeUnavailable, "making a new SSH host key failed: %s", lastLine(se))
	}
	return lastLine(so), nil
}
