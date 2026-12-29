#!/bin/bash
# host.sh <mac> [secs]: host h takes the MAC and pings the LAN in VLAN 200 and in Default for a few
# seconds; prints what got through and the port's state after
ns() { local n=$1; shift; sudo ip netns exec "$n" "$@"; }
mac=$1; secs=${2:-6}
ns h ip link set hh address "$mac"
ns h ip neigh flush all; ns lan ip neigh flush all
end=$((SECONDS + secs)); w=0; d=0
while [ $SECONDS -lt $end ]; do
  ns h ping -c 1 -W 1 -I hh 198.51.100.16 >/dev/null 2>&1 && w=$((w + 1))
  ns h ping -c 1 -W 1 -I hh 192.0.2.16 >/dev/null 2>&1 && d=$((d + 1))
done
echo "host $mac: VLAN200 replies $w, Default replies $d"
echo "    $(sudo python3 /tmp/state.py Ethernet8)"
echo "    row: $(sonic-db-cli STATE_DB hgetall 'DUI_DOT1X_TABLE|Ethernet8')"
