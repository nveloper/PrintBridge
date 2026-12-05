#!/bin/sh
# Installs or updates PrintBridge from the latest GitHub release.
#
#   sudo sh install.sh relay                      # the relay in the remote network
#   sudo sh install.sh sbc [sbc-setup options]    # the SBC with the printer
#
# For "sbc", options after the role go to deploy/sbc-setup.sh, e.g.
#   sudo sh install.sh sbc --allow 10.8.0.0/24
#
# The repository is private, so downloads need a GitHub token with read
# access to it:  sudo GITHUB_TOKEN=... sh install.sh relay
# Run it again at any time to update; existing configuration is kept.
set -eu

REPO=${PRINTBRIDGE_REPO:-StaticDoDoubleG/PrintBridge}
TAG=latest
ROLE=${1:-}
[ $# -gt 0 ] && shift
case $ROLE in
relay | sbc) ;;
*) echo "usage: install.sh relay|sbc [sbc-setup options]" >&2; exit 2 ;;
esac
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
		echo "Download failed. The repository is private: set GITHUB_TOKEN." >&2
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

NEWCONF=
if [ ! -f /etc/printbridge/config.toml ]; then
	example=config.example.toml
	[ "$ROLE" = sbc ] && example=config.sbc.example.toml
	install -Dm644 "$SRC/deploy/$example" /etc/printbridge/config.toml
	NEWCONF=1
fi

if [ "$ROLE" = sbc ]; then
	apt-get install -y -qq cups cups-filters avahi-daemon printer-driver-escpr sane-utils
	install -Dm644 "$SRC/deploy/printbridge-scan.conf" /etc/systemd/system/printbridge.service.d/scan.conf
	sh "$SRC/deploy/sbc-setup.sh" "$@" || echo "Printer setup did not finish; rerun: sh /usr/share/printbridge/deploy/sbc-setup.sh" >&2
fi

systemctl daemon-reload
if [ -n "$NEWCONF" ]; then
	systemctl enable printbridge >/dev/null 2>&1
	echo
	echo "Installed. Edit /etc/printbridge/config.toml (addresses, interface), then:"
	echo "  printbridge -config /etc/printbridge/config.toml -probe"
	echo "  systemctl start printbridge"
else
	systemctl restart printbridge
	echo "Updated and restarted."
fi
