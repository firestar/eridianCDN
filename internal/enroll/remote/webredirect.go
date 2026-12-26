package remote

import (
	"context"
	"fmt"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// In-VM port redirect for cloud edges created with open_web (card PD5).
// The managed firewall opens TCP 80 and 443 to everyone; the edge runs
// unprivileged on edge.listen (7403) and edge.tls_listen (7443), so the
// server redirects 80 and 443 to those ports: nftables (iptables when nft
// is missing) on Linux, applied at boot by eridian-web-redirect.service;
// netsh portproxy on Windows (the edge then sees 127.0.0.1 as the client
// address). Host firewalls (firewalld, ufw, Windows Firewall) are opened
// for the ports when active. ACME HTTP-01 reaches the edges this way; the
// controller is never involved.

// webRedirectApply is /etc/eridian/web-redirect.sh: idempotent, "stop"
// removes the rules. %[1]d is the HTTP port, %[2]d the HTTPS port.
const webRedirectApply = `#!/bin/sh
# Written by Eridian (open_web, card PD5): public TCP 80 -> %[1]d (edge.listen)
# and 443 -> %[2]d (edge.tls_listen). The edge runs unprivileged; this is how
# ports 80 and 443 reach it. "web-redirect.sh stop" removes the rules.
set -u
mode=${1:-start}
if command -v nft >/dev/null 2>&1; then
	nft delete table inet eridian_web >/dev/null 2>&1 || true
	[ "$mode" = stop ] && exit 0
	printf '%%s\n' 'table inet eridian_web {' '  chain prerouting {' \
		'    type nat hook prerouting priority dstnat; policy accept;' \
		'    tcp dport 80 redirect to :%[1]d' '    tcp dport 443 redirect to :%[2]d' '  }' '}' | nft -f -
	exit $?
fi
found=
for ipt in iptables ip6tables; do
	command -v "$ipt" >/dev/null 2>&1 || continue
	found=1
	for pair in 80:%[1]d 443:%[2]d; do
		from=${pair%%%%:*} to=${pair#*:}
		while "$ipt" -t nat -D PREROUTING -p tcp --dport "$from" -j REDIRECT --to-ports "$to" >/dev/null 2>&1; do :; done
		[ "$mode" = stop ] || "$ipt" -t nat -A PREROUTING -p tcp --dport "$from" -j REDIRECT --to-ports "$to" || exit 1
	done
done
[ -n "$found" ] || { echo "neither nft nor iptables is installed" >&2; exit 1; }
`

// webRedirectLinux installs the redirect. Arguments: etc dir (default
// /etc/eridian) and systemd unit dir (default /etc/systemd/system).
func webRedirectLinux(httpPort, httpsPort int) string {
	return `# eridian:web-redirect
set -eu
etc=${1:-/etc/eridian} units=${2:-/etc/systemd/system}
install -d -m 0755 "$etc"
cat >"$etc/web-redirect.sh.tmp" <<'ERIDIAN_EOF'
` + fmt.Sprintf(webRedirectApply, httpPort, httpsPort) + `ERIDIAN_EOF
chmod 0755 "$etc/web-redirect.sh.tmp"
mv "$etc/web-redirect.sh.tmp" "$etc/web-redirect.sh"
"$etc/web-redirect.sh" start || { echo "cannot install the port redirect" >&2; exit 70; }
ports="80 443 ` + fmt.Sprintf("%d %d", httpPort, httpsPort) + `"
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
	for p in $ports; do firewall-cmd -q --permanent --add-port="$p/tcp" || true; firewall-cmd -q --add-port="$p/tcp" || true; done
fi
if command -v ufw >/dev/null 2>&1; then
	case "$(ufw status 2>/dev/null)" in *"Status: active"*) for p in $ports; do ufw allow "$p/tcp" >/dev/null || true; done ;; esac
fi
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	install -d -m 0755 "$units"
	cat >"$units/eridian-web-redirect.service" <<ERIDIAN_UNIT
[Unit]
Description=Eridian: redirect public TCP 80/443 to the edge listeners
After=network-pre.target
Before=network-online.target eridian.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$etc/web-redirect.sh start
ExecStop=$etc/web-redirect.sh stop

[Install]
WantedBy=multi-user.target
ERIDIAN_UNIT
	systemctl daemon-reload >/dev/null 2>&1 || true
	systemctl enable eridian-web-redirect.service >/dev/null 2>&1 || true
fi
echo redirected
`
}

// winWebRedirect forwards 80 and 443 with netsh portproxy and opens them
// in Windows Firewall. {0} is the HTTP port, {1} the HTTPS port.
const winWebRedirect = psPrelude + `# eridian:web-redirect
$pairs = @(@(80, {0}), @(443, {1}))
foreach ($p in $pairs) {
  & netsh interface portproxy delete v4tov4 listenport=$($p[0]) listenaddress=0.0.0.0 | Out-Null
  & netsh interface portproxy add v4tov4 listenport=$($p[0]) listenaddress=0.0.0.0 connectport=$($p[1]) connectaddress=127.0.0.1 | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "netsh portproxy failed for port $($p[0])" }
}
Set-Service -Name iphlpsvc -StartupType Automatic
Start-Service -Name iphlpsvc
Remove-NetFirewallRule -Name 'eridian-web' -ErrorAction SilentlyContinue
New-NetFirewallRule -Name 'eridian-web' -DisplayName 'Eridian web (TCP 80, 443)' -Direction Inbound -Protocol TCP -LocalPort 80,443 -Action Allow | Out-Null
[Console]::Out.Write('redirected')
`

// Install installs Eridian (install), opens the control and role ports
// in an active host firewall on Linux (hostfirewall.go, card B8) and, for
// edges created with open_web, redirects ports 80 and 443 to the edge
// listeners.
func (c *CloudInstaller) Install(ctx context.Context, req cloud.InstallRequest) (cloud.InstallResult, error) {
	res, err := c.install(ctx, req)
	if err != nil {
		return res, err
	}
	if req.Target.Transport != cloud.TransportWinRM {
		did, err := c.openHostFirewall(ctx, req)
		if err != nil {
			return res, fmt.Errorf("host firewall: %w", err)
		}
		if did == "" {
			did = apiv1.HostFirewallNone
		}
		res.HostFirewall = did
		if req.Progress != nil && did != apiv1.HostFirewallNone {
			req.Progress(hostFirewallStep(hostFirewallPorts(req.ControlListen, req.Roles), did))
		}
	} else {
		res.HostFirewall = apiv1.HostFirewallWindows
	}
	if req.WebRedirect == nil {
		return res, nil
	}
	if req.Progress != nil {
		req.Progress(fmt.Sprintf("redirecting public ports 80 and 443 to the edge listeners %d and %d", req.WebRedirect.HTTPPort, req.WebRedirect.HTTPSPort))
	}
	if err := c.webRedirect(ctx, req); err != nil {
		return res, fmt.Errorf("port redirect for open_web: %w", err)
	}
	return res, nil
}

func validPort(p int) bool { return p > 0 && p < 65536 }

// webRedirect runs the redirect script over the bootstrap credential.
func (c *CloudInstaller) webRedirect(ctx context.Context, req cloud.InstallRequest) error {
	w := req.WebRedirect
	if !validPort(w.HTTPPort) || !validPort(w.HTTPSPort) {
		return cloud.Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid redirect ports %d/%d", w.HTTPPort, w.HTTPSPort))
	}
	t := req.Target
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
		script := strings.NewReplacer("{0}", fmt.Sprint(w.HTTPPort), "{1}", fmt.Sprint(w.HTTPSPort)).Replace(winWebRedirect)
		so, se, code, err := cl.exec(ctx, shell, psEncoded(script), nil)
		if err != nil {
			return err
		}
		if code != 0 || !strings.Contains(so, "redirected") {
			return apiv1.Errorf(apiv1.CodeUnavailable, "the port redirect failed: %s", lastLine(se))
		}
		return nil
	}
	s := c.session(t, &req)
	cl, err := (&sshDriver{dial: c.dial}).connect(ctx, s)
	if err != nil {
		return asCloudError(err, t.HostKey)
	}
	defer cl.Close()
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	so, se, code, err := sshExec(rctx, cl, "sudo -n sh -s", strings.NewReader(webRedirectLinux(w.HTTPPort, w.HTTPSPort)))
	if err != nil {
		return err
	}
	if code != 0 || !strings.Contains(so, "redirected") {
		return apiv1.Errorf(apiv1.CodeUnavailable, "the port redirect failed (exit %d): %s", code, lastLine(se))
	}
	return nil
}
