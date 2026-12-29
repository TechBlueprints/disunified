#!/bin/bash
# radius-vlan spec 5.2 on the VS: one run, every order, then the events
st() { sleep ${1:-3}; echo "    $(sudo python3 /tmp/state.py Ethernet8)"; }
echo "# start: Ethernet8 untagged in Vlan4093 (the hold VLAN) in CONFIG_DB"; st 0; bash /tmp/probe.sh
echo; echo "# A. in-first: Vlan200 untagged in, then Vlan4093 out"; sudo python3 /tmp/move.py in-first Ethernet8 4093 200; st 1
echo; echo "# back to the hold, out-first"; sudo python3 /tmp/move.py back Ethernet8 200 4093; st 4
echo; echo "# B. out-first: Vlan4093 out, then Vlan200 untagged in"; sudo python3 /tmp/move.py out-first Ethernet8 4093 200; st 4
echo; echo "# C. anchored, to the hold: Vlan4092 tagged in, Vlan200 out, Vlan4093 untagged in, Vlan4092 out"; sudo python3 /tmp/move.py anchored Ethernet8 200 4093; st 1; bash /tmp/probe.sh
echo; echo "# C. anchored, to Vlan200 untagged"; sudo python3 /tmp/move.py anchored Ethernet8 4093 200; st 1; bash /tmp/probe.sh
echo; echo "# C. anchored, to Vlan4094 untagged + Vlan200 tagged"; sudo python3 /tmp/move.py anchored Ethernet8 200 4094 200; st 1; bash /tmp/probe.sh
echo; echo "# events"; bash /tmp/events.sh 2>&1 | grep -v "^Usage\|^Try\|^$\|^Error"; bash /tmp/events2.sh 2>&1
bash /tmp/probe.sh
