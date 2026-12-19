#!/bin/sh
# Meridian post-install (deb: configure; rpm: $1 = 1 install, 2 upgrade).
#
# Unattended installs are driven by environment variables, read only when no
# configuration exists yet:
#   MERIDIAN_ROLES           comma-separated roles (default: controller)
#   MERIDIAN_CONTROLLER_URL  https node-listener URL, for node-only roles
#   MERIDIAN_LISTEN          controller console/API listen address
#   MERIDIAN_NO_START=1      install and enable but do not start the service
# Existing configuration and state are never modified.
set -e

bin=/usr/bin/meridian
confdir=/etc/meridian
conf=$confdir/meridian.json
datadir=/var/lib/meridian

getent group meridian >/dev/null 2>&1 || groupadd --system meridian
if ! getent passwd meridian >/dev/null 2>&1; then
	nologin=$(command -v nologin 2>/dev/null || echo /usr/sbin/nologin)
	useradd --system --gid meridian --home-dir "$datadir" --no-create-home \
		--shell "$nologin" --comment "Meridian service" meridian
fi

install -d -m 0750 -o root -g meridian "$confdir"
install -d -m 0750 -o meridian -g meridian "$datadir"

fresh=no
if [ ! -e "$conf" ]; then
	fresh=yes
	roles=${MERIDIAN_ROLES:-controller}
	tmp=$(mktemp "$confdir/.meridian.json.XXXXXX")
	trap 'rm -f "$tmp"' EXIT
	if ! "$bin" config example --role "$roles" \
		${MERIDIAN_CONTROLLER_URL:+--controller-url "$MERIDIAN_CONTROLLER_URL"} \
		${MERIDIAN_LISTEN:+--listen "$MERIDIAN_LISTEN"} >"$tmp"; then
		echo "meridian: invalid MERIDIAN_ROLES=$roles (use controller, agent, lookup, edge)" >&2
		exit 1
	fi
	chown root:meridian "$tmp"
	chmod 0640 "$tmp"
	mv "$tmp" "$conf"
	trap - EXIT
fi

if ! "$bin" config validate --config "$conf" >/dev/null; then
	echo "meridian: $conf is invalid; fix it, then run: systemctl restart meridian" >&2
	exit 0
fi

start=yes
[ -n "${MERIDIAN_NO_START:-}" ] && start=no
# A fresh node-only install has no controller to reach until the operator
# supplies one, so it is enabled but left stopped.
if [ "$fresh" = yes ] && [ -z "${MERIDIAN_CONTROLLER_URL:-}" ]; then
	case ",${MERIDIAN_ROLES:-controller}," in
	*,controller,*) ;;
	*) start=no ;;
	esac
fi

if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
	systemctl enable meridian.service >/dev/null 2>&1 || true
	if [ "$start" = yes ]; then
		# restart picks up a new binary on upgrade; starts it on first install.
		systemctl restart meridian.service || echo "meridian: service failed to start; see: journalctl -u meridian" >&2
	fi
fi

if url=$("$bin" setup-url --config "$conf" 2>/dev/null); then
	echo "Meridian is installed. Open $url to create the owner account."
	echo "The one-time setup token is in $datadir/controller/bootstrap-token (read it as root)."
else
	echo "Meridian node role installed. Enroll with an invitation from the console:"
	echo "  MERIDIAN_ENROLL_TOKEN=<token> $bin enroll --config $conf"
	echo "Then: systemctl start meridian"
fi
exit 0
