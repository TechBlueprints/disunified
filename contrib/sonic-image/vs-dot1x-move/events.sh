#!/bin/bash
# radius-vlan spec 5.2: Ethernet8 moved at run time (CONFIG_DB Vlan4093 untagged; APPL_DB, chip and kernel
# Vlan4094 untagged + Vlan200 tagged). Each event, then the port's state line.
st() { sleep ${1:-3}; echo "    $(sudo python3 /tmp/state.py Ethernet8)"; }
echo "start"; st 0
echo "1 vlanmgrd: VLAN|Vlan200 mtu 1500 (CONFIG_DB)"; sudo sonic-db-cli CONFIG_DB hset 'VLAN|Vlan200' mtu 1500 >/dev/null; st
echo "2 vlanmgrd: VLAN|Vlan4094 and Vlan4093 mtu 1500"; sudo sonic-db-cli CONFIG_DB hset 'VLAN|Vlan4094' mtu 1500 >/dev/null; sudo sonic-db-cli CONFIG_DB hset 'VLAN|Vlan4093' mtu 1500 >/dev/null; st
echo "3 vlanmgrd: another port (Ethernet12) added to Vlan200 and Vlan4093, then removed"; sudo config vlan member add 200 Ethernet12; sudo config vlan member add -u 4093 Ethernet12; st 2; sudo config vlan member del 200 Ethernet12; sudo config vlan member del 4093 Ethernet12; st
echo "4 portmgrd: PORT|Ethernet8 description and mtu (CONFIG_DB)"; sudo sonic-db-cli CONFIG_DB hset 'PORT|Ethernet8' description dock mtu 1500 >/dev/null; st
echo "5 a new VLAN (config vlan add 300)"; sudo config vlan add 300; st 4
echo "6 config save -y"; sudo config save -y >/dev/null 2>&1; st 1
echo "7 link flap (eth3 down 3 s, up)"; sudo ip link set eth3 down; st 3; sudo ip link set eth3 up; st 5
echo "8 l2d restart"; sudo systemctl restart disunified-l2d; st 8
echo "9 l2d stop 10 s, start"; sudo systemctl stop disunified-l2d; st 10; sudo systemctl start disunified-l2d; st 8
echo "10 the VLAN 300 removed"; sudo config vlan del 300; st 4
