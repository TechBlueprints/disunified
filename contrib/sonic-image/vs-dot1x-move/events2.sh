#!/bin/bash
st() { sleep ${1:-3}; echo "    $(sudo python3 /tmp/state.py Ethernet8)"; }
for a in $(sonic-db-cli CONFIG_DB keys "INTERFACE|Ethernet12|*" | cut -d'|' -f3); do sudo config interface ip remove Ethernet12 "$a"; done
echo "3 vlanmgrd: another port (Ethernet12) added to Vlan200 tagged and Vlan4093 untagged, then removed"; sudo config vlan member add 200 Ethernet12; sudo config vlan member add -u 4093 Ethernet12; st 2; sudo config vlan member del 200 Ethernet12; sudo config vlan member del 4093 Ethernet12; st
echo "3b Ethernet12 untagged in Vlan4094 and out"; sudo config vlan member add -u 4094 Ethernet12; st 2; sudo config vlan member del 4094 Ethernet12; st
echo "11 swss restart"; sudo systemctl reset-failed swss; sudo systemctl restart swss; for i in $(seq 1 60); do sonic-db-cli APPL_DB exists PORT_TABLE:PortInitDone | grep -q 1 && break; sleep 3; done; st 15
