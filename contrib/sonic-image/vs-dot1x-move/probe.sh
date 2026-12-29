#!/bin/bash
# what host h (Ethernet8) hears and reaches: lan pings h in Default (untagged) and in VLAN 200 (tagged)
ns() { local n=$1; shift; sudo ip netns exec "$n" "$@"; }
ns h ip neigh flush all; ns lan ip neigh flush all
own=$(cat /sys/class/net/Bridge/address)   # the switch's own frames are not the LAN's
ns h timeout 6 tcpdump -nn -e -i hh -c 50 "not ether src $own and not stp and not ether proto 0x88cc" > /tmp/h.cap 2>/dev/null &
sleep 1
ns lan ping -c 2 -W 1 -I ll 192.0.2.8 >/dev/null 2>&1; d=$?
ns lan ping -c 2 -W 1 -I l200 198.51.100.8 >/dev/null 2>&1; w=$?
wait
heard_d=$(grep -c 'who-has 192.0.2.8' /tmp/h.cap); heard_w=$(grep -c 'who-has 198.51.100.8' /tmp/h.cap)
echo "lan->h Default ping $([ $d = 0 ] && echo ok || echo fail), VLAN200 ping $([ $w = 0 ] && echo ok || echo fail); h heard ARP Default=$heard_d VLAN200=$heard_w; frames heard $(wc -l < /tmp/h.cap)"
