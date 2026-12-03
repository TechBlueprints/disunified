#!/usr/bin/env bash
# firstboot.sh <label> <image.bin> <sha256> [nol2d] (on the VS, as admin, beside
# sonic-upgrade.sh and bootmon.sh): arms the image with sonic-upgrade.sh (30 min
# dead-man), with "nol2d" takes disunified-l2d back out of the new overlay (as
# on 2026-12-03, when arm did not carry it; mstpd stays), places bootmon.sh's
# MONITOR, and reboots into the new image once.
set -eu
label=$1 bin=$2 sum=$3 mode=${4:-}
cd "$(dirname "$0")"
./sonic-upgrade.sh arm "$bin" "$sum" 30 2>&1 | grep -E "sonic-upgrade:|armed" || true
. <(sudo cat /host/sonic-upgrade.state)
rw=/host/image-${new#SONiC-OS-}/rw
if [ "$mode" = nol2d ]; then
  sudo rm -f "$rw/usr/local/sbin/disunified-l2d" "$rw/usr/sbin/bridge-stp" \
             "$rw/etc/systemd/system/disunified-l2d.service" \
             "$rw/etc/systemd/system/multi-user.target.wants/disunified-l2d.service"
  sudo rm -rf "$rw/etc/sonic/disunified"
  echo "taken out again: l2d, its hook, unit and link, /etc/sonic/disunified (mstpd stays)"
fi
sudo find "$rw" -path '*disunified*' -o -name 'mstp*' -o -name 'bridge-stp' | sed "s|$rw||" | sort
./bootmon.sh "$label"
python3 -c "import json;print('saved hold row:', json.load(open('/etc/sonic/config_db.json')).get('STP_EXTERNAL'))"
date -u '+rebooting %FT%TZ'
sudo systemctl reboot
