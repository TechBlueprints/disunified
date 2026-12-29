#!/bin/bash
# hold-VLAN rig on the VS: host ns "h" behind Ethernet8 (eth3), LAN ns "lan" behind Ethernet16 (eth5)
set -u
ns() { local n=$1; shift; sudo ip netns exec "$n" "$@"; }
made=0
for p in "eth3 h hh" "eth5 lan ll"; do
  set -- $p
  ip link show "$1" >/dev/null 2>&1 && continue
  made=1
  sudo ip netns add "$2" 2>/dev/null || true
  sudo ip link add "$1" type veth peer name "$3"
  sudo ip link set "$3" netns "$2"
  sudo ip link set "$1" up
  ns "$2" ip link set lo up
  ns "$2" ip link set "$3" up
done
[ $made = 1 ] && { sudo systemctl reset-failed swss; sudo systemctl restart swss; }
for i in $(seq 1 120); do show interfaces status Ethernet8,Ethernet16 2>/dev/null | grep -c ' up  *up ' | grep -qx 2 && break; sleep 2; done
show interfaces status Ethernet8,Ethernet16 | tail -n 2
for p in Ethernet8 Ethernet16; do
  for a in $(sonic-db-cli CONFIG_DB keys "INTERFACE|$p|*" | cut -d'|' -f3); do sudo config interface ip remove $p "$a"; done
done
for v in 4094 200 4093; do sonic-db-cli CONFIG_DB exists "VLAN|Vlan$v" | grep -q 1 || sudo config vlan add $v; done
sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan4094|Ethernet16" | grep -q 1 || sudo config vlan member add -u 4094 Ethernet16
sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan200|Ethernet16" | grep -q 1 || sudo config vlan member add 200 Ethernet16
sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan4093|Ethernet8" | grep -q 1 || sudo config vlan member add -u 4093 Ethernet8
ns lan ip link show l200 >/dev/null 2>&1 || { ns lan ip link add link ll name l200 type vlan id 200; ns lan ip link set l200 up; }
ns lan ip addr replace 192.0.2.16/24 dev ll; ns lan ip addr replace 198.51.100.16/24 dev l200
ns h ip addr replace 192.0.2.8/24 dev hh; ns h ip addr replace 198.51.100.8/24 dev hh
show vlan brief
echo setup done
