#!/usr/bin/env bash
# Installs or upgrades Gozar on a Linux server with systemd. Run as root.
#
#   install.sh                     download the latest release
#   install.sh ./gozar-linux-amd64 use a binary you copied over (no internet needed)
#   install.sh uninstall           remove the program, keep /var/lib/gozar
#
# Running it again upgrades and keeps all data and settings.
set -euo pipefail

REPO=sadrazkh/gozar
BIN=/usr/local/bin/gozar
UNIT=/etc/systemd/system/gozar.service
DATA=/var/lib/gozar
ENV_FILE=/etc/gozar.env

say() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "run this as root (sudo)"
command -v systemctl >/dev/null || die "systemd is required"

if [ "${1:-}" = uninstall ]; then
	systemctl disable --now gozar 2>/dev/null || true
	rm -f "$UNIT" "$BIN"
	systemctl daemon-reload
	say "Removed. Your data is still in $DATA; delete it yourself if you no longer need it."
	exit 0
fi

case "$(uname -m)" in
	x86_64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported CPU: $(uname -m)" ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ -n "${1:-}" ]; then
	[ -f "$1" ] || die "no such file: $1"
	cp "$1" "$tmp/gozar"
else
	command -v curl >/dev/null || die "curl is required to download the release"
	file=gozar-linux-$arch
	url=https://github.com/$REPO/releases/latest/download
	say "Downloading $file"
	curl -fsSL --retry 3 -o "$tmp/gozar" "$url/$file" ||
		die "download failed. Copy $file from https://github.com/$REPO/releases to this server and run: install.sh ./$file"
	curl -fsSL --retry 3 -o "$tmp/checksums.txt" "$url/checksums.txt" || die "could not download checksums.txt"
	want=$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")
	have=$(sha256sum "$tmp/gozar" | cut -d' ' -f1)
	[ -n "$want" ] && [ "$want" = "$have" ] || die "checksum mismatch, nothing was installed"
fi
chmod 755 "$tmp/gozar"
"$tmp/gozar" version >/dev/null || die "this binary does not run on this machine"

# port_of NAME DEFAULT: the port that NAME in the settings file asks for. Prints
# nothing for a value with an address (1.2.3.4:443): others may share that port.
port_of() {
	local v
	v=$(sed -n "s/^[[:space:]]*$1=//p" "$ENV_FILE" 2>/dev/null | tail -n 1 | tr -d "\"' \t\r" || true)
	case "$v" in
		'') echo "$2" ;;
		:*) echo "${v#:}" ;;
	esac
}

# Somebody else on our ports would leave a half-working server.
if ! systemctl is-active --quiet gozar && command -v ss >/dev/null; then
	for port in $(port_of GOZAR_HTTP 80) $(port_of GOZAR_HTTPS 443) $(port_of GOZAR_PANEL 8443); do
		busy=$(ss -Hltnp "sport = :$port" || true)
		[ -z "$busy" ] || die "port $port is already in use, stop that program first:
$busy"
	done
fi

id gozar >/dev/null 2>&1 || useradd --system --home-dir "$DATA" --shell /usr/sbin/nologin gozar
install -d -m 700 -o gozar -g gozar "$DATA"
install -m 755 "$tmp/gozar" "$BIN"

cat >"$UNIT" <<'UNIT_EOF'
[Unit]
Description=Gozar edge proxy, DNS and panel
Documentation=https://github.com/sadrazkh/gozar
After=network-online.target
Wants=network-online.target

[Service]
User=gozar
Group=gozar
Environment=GOZAR_DATA=/var/lib/gozar
EnvironmentFile=-/etc/gozar.env
ExecStart=/usr/local/bin/gozar serve
Restart=always
RestartSec=2
TimeoutStopSec=40
LimitNOFILE=1048576
StateDirectory=gozar
StateDirectoryMode=0700
UMask=0077

AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictNamespaces=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
UNIT_EOF

# Shown right away: it is kept nowhere, and the start below may fail.
if [ ! -f "$DATA/gozar.db" ]; then
	say "Panel login, shown only this once:"
	runuser -u gozar -- env GOZAR_DATA="$DATA" "$BIN" admin | sed 's/^/  /'
fi

systemctl daemon-reload
systemctl enable --quiet gozar
systemctl restart gozar
sleep 2
systemctl is-active --quiet gozar || {
	journalctl -u gozar -n 20 --no-pager >&2
	die "gozar did not start, see the log above"
}

ip=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' || true)
say "$("$BIN" version) is running"
echo
echo "  Panel:  https://${ip:-YOUR-SERVER-IP}:8443"
echo "  The browser warns about its certificate until you set a panel hostname."
echo
echo "  Open these ports in your firewall: 80/tcp 443/tcp 8443/tcp 53/udp 53/tcp"
if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q '^Status: active'; then
	echo "  ufw is active here:  ufw allow 80,443,8443,53/tcp && ufw allow 53/udp"
fi
echo "  Forgot the password?  runuser -u gozar -- env GOZAR_DATA=$DATA gozar admin"
