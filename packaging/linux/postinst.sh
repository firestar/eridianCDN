#!/bin/sh
# Eridian post-install (deb: configure; rpm: $1 = 1 install, 2 upgrade).
#
# Unattended installs are driven by environment variables, read only when no
# configuration exists yet:
#   ERIDIAN_ROLES           comma-separated roles (default: controller)
#   ERIDIAN_CONTROLLER_URL  https node-listener URL, for node-only roles on
#                           the controller's LAN
#   ERIDIAN_CONTROL_LISTEN  node control listener the controller dials
#                           (host:port, e.g. :7405), for servers off the
#                           controller's LAN; replaces ERIDIAN_CONTROLLER_URL
#   ERIDIAN_CONTROLLER_CA   cluster CA fingerprint sha256:<hex> the control
#                           listener accepts (with ERIDIAN_CONTROL_LISTEN)
#   ERIDIAN_LISTEN          controller console/API listen address
#   ERIDIAN_NO_START=1      install and enable but do not start the service
# Existing configuration and state are never modified.
set -e

bin=/usr/bin/eridian
confdir=/etc/eridian
conf=$confdir/eridian.json
datadir=/var/lib/eridian


getent group eridian >/dev/null 2>&1 || groupadd --system eridian
if ! getent passwd eridian >/dev/null 2>&1; then
	nologin=$(command -v nologin 2>/dev/null || echo /usr/sbin/nologin)
	useradd --system --gid eridian --home-dir "$datadir" --no-create-home \
		--shell "$nologin" --comment "Eridian service" eridian
fi

install -d -m 0750 -o root -g eridian "$confdir"
install -d -m 0750 -o eridian -g eridian "$datadir"
# Default share location. The unit's ReadWritePaths=-/srv/eridian is
# skipped when the folder is missing at start, so a share folder created
# there later would stay read-only to the service until a restart (and a
# cloud server's share assignment could never create it): create it now.
[ -e /srv/eridian ] || install -d -m 0755 -o eridian -g eridian /srv/eridian

fresh=no
if [ ! -e "$conf" ]; then
	fresh=yes
	roles=${ERIDIAN_ROLES:-controller}
	tmp=$(mktemp "$confdir/.eridian.json.XXXXXX")
	trap 'rm -f "$tmp"' EXIT
	if ! "$bin" config example --role "$roles" \
		${ERIDIAN_CONTROLLER_URL:+--controller-url "$ERIDIAN_CONTROLLER_URL"} \
		${ERIDIAN_CONTROL_LISTEN:+--control-listen "$ERIDIAN_CONTROL_LISTEN"} \
		${ERIDIAN_CONTROLLER_CA:+--controller-ca "$ERIDIAN_CONTROLLER_CA"} \
		${ERIDIAN_LISTEN:+--listen "$ERIDIAN_LISTEN"} >"$tmp"; then
		echo "eridian: invalid ERIDIAN_ROLES=$roles (use controller, agent, lookup, edge)" >&2
		exit 1
	fi
	chown root:eridian "$tmp"
	chmod 0640 "$tmp"
	mv "$tmp" "$conf"
	trap - EXIT
fi

if ! "$bin" config validate --config "$conf" >/dev/null; then
	echo "eridian: $conf is invalid; fix it, then run: systemctl restart eridian" >&2
	exit 0
fi

start=yes
[ -n "${ERIDIAN_NO_START:-}" ] && start=no
# A fresh node-only install has no controller to reach until the operator
# supplies one, so it is enabled but left stopped. With a control listener
# it needs none: it waits for the controller to dial it.
if [ "$fresh" = yes ] && [ -z "${ERIDIAN_CONTROLLER_URL:-}" ] && [ -z "${ERIDIAN_CONTROL_LISTEN:-}" ]; then
	case ",${ERIDIAN_ROLES:-controller}," in
	*,controller,*) ;;
	*) start=no ;;
	esac
fi

if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
	systemctl enable eridian.service >/dev/null 2>&1 || true
	if [ "$start" = yes ]; then
		# restart picks up a new binary on upgrade; starts it on first install.
		systemctl restart eridian.service || echo "eridian: service failed to start; see: journalctl -u eridian" >&2
	fi
fi

if url=$("$bin" setup-url --config "$conf" 2>/dev/null); then
	echo "Eridian is installed. Open $url to create the owner account."
	echo "The one-time setup token is in $datadir/controller/bootstrap-token (read it as root)."
elif [ "$fresh" = yes ] && [ -n "${ERIDIAN_CONTROL_LISTEN:-}" ]; then
	echo "Eridian node role installed with a control listener on $ERIDIAN_CONTROL_LISTEN."
	echo "It never dials the controller: start enrollment in the console (Add server, elsewhere)"
	echo "and confirm this node key fingerprint there:"
	"$bin" identity --config "$conf" || true
else
	echo "Eridian node role installed. Enroll with an invitation from the console:"
	echo "  ERIDIAN_ENROLL_TOKEN=<token> $bin enroll --config $conf"
	echo "Then: systemctl start eridian"
fi
exit 0
