#!/usr/bin/env bash
# setup.sh (on the VS, as admin): the VS's L2 as the DX010 runs it -- no routed
# port, every port an untagged member of Vlan4094, the in-band address there --
# saved, so an image install migrates it (docs/drivers/sonic.md 11.45).
set -eu
addr=${1:-192.0.2.1/16}
for k in $(sonic-db-cli CONFIG_DB keys 'INTERFACE|Ethernet*|*'); do
  p=${k#INTERFACE|}; sudo config interface ip remove "${p%%|*}" "${p#*|}"
done
sonic-db-cli CONFIG_DB keys 'VLAN|Vlan4094' | grep -q . || sudo config vlan add 4094
for p in $(sonic-db-cli CONFIG_DB keys 'PORT|Ethernet*' | sed 's/^PORT|//' | sort -V); do
  sonic-db-cli CONFIG_DB keys "VLAN_MEMBER|Vlan4094|$p" | grep -q . || sudo config vlan member add -u 4094 "$p"
done
sonic-db-cli CONFIG_DB keys "VLAN_INTERFACE|Vlan4094|$addr" | grep -q . || sudo config interface ip add Vlan4094 "$addr"
sudo config save -y
echo "Vlan4094: $(sonic-db-cli CONFIG_DB keys 'VLAN_MEMBER|Vlan4094|*' | wc -l) members, $addr"
