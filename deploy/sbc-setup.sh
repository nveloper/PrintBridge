#!/bin/sh
# Set up the CUPS queue for a USB printer on the SBC.
#
#   sudo deploy/sbc-setup.sh [--dry-run] [--name QUEUE] [--ppd MODEL]
#                            [--allow NET[,NET]] [--lock] [DEVICE-URI]
#
# Finds the USB printer, picks a driver for it, creates a shared queue
# and opens CUPS up: printer sharing on, and no login for anything
# unless --lock is given (then adding, deleting and modifying printers
# and changing server settings need one). --allow lets further networks
# in, e.g. the VPN subnet the relay connects from. PrintBridge itself
# contains no drivers: everything printer-specific lives here.
set -eu

DRY= NAME= PPD= URI= ALLOW= MODE=open
while [ $# -gt 0 ]; do
	case $1 in
	--dry-run) DRY=1 ;;
	--name) NAME=$2; shift ;;
	--ppd) PPD=$2; shift ;;
	--allow) ALLOW=$2; shift ;;
	--lock) MODE=lock ;;
	-*) echo "unknown option $1" >&2; exit 2 ;;
	*) URI=$1 ;;
	esac
	shift
done
run() { if [ -n "$DRY" ]; then echo "+ $*"; else "$@"; fi; }

# Models the ESC/P-R driver does not list by name, mapped to the series
# that shares their print engine (the Wi-Fi variant of the same body).
# Add a line here when a new printer needs it.
fallback() {
	case $1 in
	"L3200 Series" | "L3210 Series") echo "L3250 Series" ;;
	"L1210 Series") echo "L1250 Series" ;;
	esac
}

if ! command -v lpadmin >/dev/null || ! [ -x /usr/lib/cups/filter/epson-escpr ]; then
	run apt-get install -y cups cups-filters avahi-daemon printer-driver-escpr
fi

if [ -z "$URI" ]; then
	found=$(lpinfo -v | awk '$1 == "direct" && $2 ~ /^usb:/ { print $2 }')
	case $(printf '%s\n' "$found" | grep -c .) in
	0) echo "No USB printer found. Is it connected and switched on? (lpinfo -v)" >&2; exit 1 ;;
	1) URI=$found ;;
	*) echo "Several USB printers found; pass one as the argument:" >&2
	   printf '  %s\n' $found >&2; exit 1 ;;
	esac
fi

# usb://EPSON/L3200%20Series?serial=...  ->  "EPSON", "L3200 Series"
decode() { printf '%s' "$1" | sed 's/%20/ /g; s/+/ /g'; }
rest=${URI#usb://}; rest=${rest%%\?*}
make=$(decode "${rest%%/*}")
model=$(decode "${rest#*/}")
echo "Printer: $make $model ($URI)"

# Driver names look like: "<ppd> EPSON L3250 Series , Epson Inkjet ..."
find_ppd() { lpinfo -m | awk -v m=" $1 ," 'index(toupper($0), toupper(m)) { print $1; exit }'; }
if [ -n "$PPD" ]; then
	ppd=$(find_ppd "$PPD")
else
	ppd=$(find_ppd "$model")
	if [ -z "$ppd" ]; then
		alt=$(fallback "$model")
		if [ -n "$alt" ]; then
			ppd=$(find_ppd "$alt")
			[ -n "$ppd" ] && echo "No driver entry for \"$model\"; using the one for \"$alt\" (same print engine)."
		fi
	fi
fi
if [ -z "$ppd" ]; then
	echo "No driver found for \"${PPD:-$model}\"." >&2
	echo "List candidates with:  lpinfo -m | grep -i '$make'" >&2
	echo "then rerun with:       --ppd \"<model as shown, e.g. L3250 Series>\"" >&2
	exit 1
fi
echo "Driver:  $ppd"

if [ -z "$NAME" ]; then
	NAME=$(printf '%s_%s' "$make" "${model% Series}" | tr -c 'A-Za-z0-9_\n' '_')
fi
echo "Queue:   $NAME"

run lpadmin -p "$NAME" -E -v "$URI" -m "$ppd" -D "$make $model" -o printer-is-shared=true
run cupsctl --share-printers --remote-admin

# Login rules and allowed networks (see "printbridge cups-access").
if command -v printbridge >/dev/null; then
	run printbridge cups-access -allow "@LOCAL${ALLOW:+,$ALLOW}" "$MODE"
	run systemctl restart cups
else
	echo "printbridge is not installed here; after installing it run:" >&2
	echo "  printbridge cups-access -allow @LOCAL${ALLOW:+,$ALLOW} $MODE && systemctl restart cups" >&2
fi

cat <<MSG

Done. Next:
  - print a test page:  lp -d $NAME /usr/share/cups/data/testprint
  - on the relay:       printbridge -config /etc/printbridge/config.toml -probe
MSG
