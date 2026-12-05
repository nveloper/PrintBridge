#!/bin/sh
# Installs or updates PrintBridge from the latest GitHub release.
#
#   sudo sh install.sh relay --sbc-ip IP [--interface IF]
#   sudo sh install.sh sbc   --sbc-ip IP [sbc-setup options]
#
# --sbc-ip is the address the relay reaches the SBC at (its VPN address,
# or its LAN address when the relay joins network A's VPN). --interface
# pins the relay's LAN interface; without it the LAN is found by itself.
# Both go into a new /etc/printbridge/config.toml.
# For "sbc", other options go to deploy/sbc-setup.sh, e.g.
#   sudo sh install.sh sbc --sbc-ip 10.8.0.1 --allow 10.8.0.0/24
#
# Run it again at any time to update; existing configuration is kept,
# and on the SBC so is the printer setup unless options are given.
# --reset starts over instead: the service is stopped, the old
# configuration and state (certificate, scans) are moved aside to
# *.old-DATE, and a fresh configuration is written from the options.
# GITHUB_TOKEN, if set, is used for the download (private forks).
set -eu

REPO=${PRINTBRIDGE_REPO:-nveloper/PrintBridge}
TAG=latest
usage() { echo "usage: install.sh relay|sbc --sbc-ip IP [--interface IF] [--reset] [sbc-setup options]" >&2; exit 2; }
ROLE=${1:-}
[ $# -gt 0 ] && shift
case $ROLE in
relay | sbc) ;;
*) usage ;;
esac

# Take our own options out; the rest stay in "$@" for sbc-setup.sh.
SBC_IP= IFACE= RESET=
n=$#
while [ "$n" -gt 0 ]; do
	case $1 in
	--reset) RESET=1; shift; n=$((n - 1)) ;;
	--sbc-ip | --interface)
		[ "$n" -ge 2 ] || usage
		if [ "$1" = --sbc-ip ]; then SBC_IP=$2; else IFACE=$2; fi
		shift 2; n=$((n - 2)) ;;
	*) set -- "$@" "$1"; shift; n=$((n - 1)) ;;
	esac
done
case $SBC_IP in *[!0-9A-Fa-f.:]*) echo "bad --sbc-ip: $SBC_IP" >&2; exit 2 ;; esac
case $IFACE in *[!A-Za-z0-9._@-]*) echo "bad --interface: $IFACE" >&2; exit 2 ;; esac
[ "$ROLE" = relay ] || [ -z "$IFACE" ] || { echo "--interface is for relay only" >&2; exit 2; }
[ "$(id -u)" -eq 0 ] || { echo "run as root (sudo)" >&2; exit 1; }

case $(uname -m) in
x86_64 | amd64) ARCH=amd64 ;;
aarch64 | arm64) ARCH=arm64 ;;
armv7*) ARCH=armv7 ;;
armv6*) ARCH=armv6 ;;
*) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
NAME=printbridge-linux-$ARCH

command -v curl >/dev/null || { apt-get update -qq && apt-get install -y -qq curl ca-certificates; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# fetch ASSET OUT: public repos use the plain download URL, private ones
# go through the API with the token.
fetch() {
	if [ -z "${GITHUB_TOKEN:-}" ]; then
		curl -fsSL -o "$2" "https://github.com/$REPO/releases/download/$TAG/$1" && return
		echo "Download failed: https://github.com/$REPO/releases/download/$TAG/$1" >&2
		exit 1
	fi
	auth="Authorization: Bearer $GITHUB_TOKEN"
	[ -f "$TMP/release.json" ] ||
		curl -fsSL -H "$auth" -o "$TMP/release.json" "https://api.github.com/repos/$REPO/releases/tags/$TAG"
	id=$(tr -d ' \t\r' <"$TMP/release.json" | tr ',{' '\n\n' | awk -v n="\"name\":\"$1\"" '
		/"url":"https:\/\/api.github.com\/repos\/.*\/releases\/assets\// { split($0, a, "/assets/"); gsub(/[^0-9].*/, "", a[2]); id = a[2] }
		index($0, n) { print id; exit }')
	[ -n "$id" ] || { echo "$1 not found in the $TAG release" >&2; exit 1; }
	curl -fsSL -H "$auth" -H "Accept: application/octet-stream" -o "$2" \
		"https://api.github.com/repos/$REPO/releases/assets/$id"
}

echo "Downloading $NAME..."
fetch "$NAME.tar.gz" "$TMP/pb.tar.gz"
fetch SHA256SUMS "$TMP/SHA256SUMS"
(cd "$TMP" && grep " $NAME.tar.gz\$" SHA256SUMS | sed "s/$NAME.tar.gz/pb.tar.gz/" | sha256sum -c --quiet -) ||
	{ echo "checksum mismatch" >&2; exit 1; }
tar -C "$TMP" -xzf "$TMP/pb.tar.gz"
SRC=$TMP/$NAME

install -m755 "$SRC/printbridge" /usr/local/bin/printbridge
rm -rf /usr/share/printbridge && mkdir -p /usr/share/printbridge
cp -r "$SRC/deploy" "$SRC/README.md" /usr/share/printbridge/
install -m644 "$SRC/deploy/printbridge.service" /etc/systemd/system/printbridge.service

if [ -n "$RESET" ]; then
	systemctl stop printbridge 2>/dev/null || true
	stamp=$(date +%Y%m%d-%H%M%S)
	for d in /etc/printbridge /var/lib/printbridge /var/lib/private/printbridge; do
		[ -e "$d" ] && mv "$d" "$d.old-$stamp" && echo "Moved $d to $d.old-$stamp"
	done
fi

NEWCONF=
if [ ! -f /etc/printbridge/config.toml ]; then
	example=config.example.toml
	[ "$ROLE" = sbc ] && example=config.sbc.example.toml
	install -Dm644 "$SRC/deploy/$example" /etc/printbridge/config.toml
	NEWCONF=1
	# The examples use 10.8.0.1 and eth0; put the real values in.
	if [ -n "$SBC_IP" ]; then
		host=$SBC_IP
		case $host in *:*) host="[$host]" ;; esac
		sed -i "s/10\.8\.0\.1/$host/g" /etc/printbridge/config.toml
	fi
	[ -z "$IFACE" ] || sed -i "s/^# interfaces = \[\"eth0\"\]/interfaces = [\"$IFACE\"]/" /etc/printbridge/config.toml
else
	[ -z "$SBC_IP$IFACE" ] ||
		echo "Keeping existing /etc/printbridge/config.toml; --sbc-ip/--interface not applied (use --reset)." >&2
	if [ "$ROLE" = relay ]; then
		conf=/etc/printbridge/config.toml
		# Older configs carried the example interface; drop it where that
		# interface does not exist so the LAN is picked automatically.
		if grep -q '^interfaces = \["eth0"\]' "$conf" && ! ip link show eth0 >/dev/null 2>&1; then
			sed -i 's/^interfaces = \["eth0"\]/# interfaces = ["eth0"]/' "$conf"
			echo "Removed interfaces = [\"eth0\"] (no such interface); the LAN interface is now picked automatically."
		fi
		# Older configs had no admin page on 8631: add one for the first upstream.
		if ! grep -Eq '^[[:space:]]*listen[[:space:]]*=[[:space:]]*"[^"]*:8631"' "$conf"; then
			url=$(sed -n 's/^[[:space:]]*url[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$conf" | head -1)
			scan=$(sed -n 's/^[[:space:]]*scan_url[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$conf" | head -1)
			if [ -n "$url" ]; then
				{
					echo
					echo '# 관제 화면: https://<릴레이 IP>:8631/ (install.sh가 추가)'
					echo '[[upstream]]'
					echo "url = \"$url\""
					echo 'listen = ":8631"'
					[ -z "$scan" ] || echo "scan_url = \"$scan\""
					echo 'advertise = false'
				} >>"$conf"
				echo "Added the admin page on port 8631 to $conf."
			fi
		fi
	fi
fi

if [ "$ROLE" = sbc ]; then
	apt-get install -y -qq cups cups-filters avahi-daemon printer-driver-escpr sane-utils
	install -Dm644 "$SRC/deploy/printbridge-scan.conf" /etc/systemd/system/printbridge.service.d/scan.conf
	# On an update the printer setup is left alone: rerunning it would
	# add a queue next to one made by hand, and reset the allowed
	# networks and the administration lock. Options (or --reset) ask
	# for it explicitly.
	if [ -n "$NEWCONF" ] || [ $# -gt 0 ]; then
		sh "$SRC/deploy/sbc-setup.sh" "$@" || echo "Printer setup did not finish; rerun: sh /usr/share/printbridge/deploy/sbc-setup.sh" >&2
	else
		echo "Printer setup kept as it is (queues, allowed networks, lock). To redo it: sudo sh /usr/share/printbridge/deploy/sbc-setup.sh --allow <VPN network>"
	fi
fi

systemctl daemon-reload
if [ -n "$NEWCONF" ]; then
	systemctl enable printbridge >/dev/null 2>&1
	echo
	if [ -z "$SBC_IP" ]; then
		echo "Installed. No --sbc-ip given: set the SBC address in /etc/printbridge/config.toml, then:"
	else
		echo "Installed. Check /etc/printbridge/config.toml, then:"
	fi
	echo "  printbridge -config /etc/printbridge/config.toml -probe"
	echo "  systemctl start printbridge"
else
	systemctl restart printbridge
	echo "Updated and restarted."
fi
