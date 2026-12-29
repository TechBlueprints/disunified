#!/usr/bin/env python3
# watch.py <port>: the port's PVID, bridge port, members and STP ports in ASIC_DB, sampled every 10 ms;
# one line per change (the VS rig's move.py sampler, standalone)
import sys, time
from swsscommon.swsscommon import SonicV2Connector
port = sys.argv[1]
db = SonicV2Connector(use_unix_socket_path=True)
for n in ("ASIC_DB", "COUNTERS_DB"):
    db.connect(n)
poid = db.get("COUNTERS_DB", "COUNTERS_PORT_NAME_MAP", port)
last = None
while True:
    pa = db.get_all("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_PORT:" + poid)
    bp = None
    for k in db.keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:*") or []:
        if db.get_all("ASIC_DB", k).get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == poid:
            bp = k.split(":", 2)[2]
    vids = {k.split(":", 2)[2]: db.get_all("ASIC_DB", k).get("SAI_VLAN_ATTR_VLAN_ID") for k in db.keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_VLAN:*") or []}
    mem, stp = [], 0
    if bp:
        for k in db.keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:*") or []:
            a = db.get_all("ASIC_DB", k)
            if a.get("SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID") == bp:
                mem.append(str(vids.get(a.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID"), "?")) + ("u" if "UNTAGGED" in a.get("SAI_VLAN_MEMBER_ATTR_VLAN_TAGGING_MODE", "") else "t"))
        for k in db.keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_STP_PORT:*") or []:
            if db.get_all("ASIC_DB", k).get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp:
                stp += 1
    s = "pvid=%s bp=%s members=%s stp_ports=%d" % (pa.get("SAI_PORT_ATTR_PORT_VLAN_ID", "1"), bp[-6:] if bp else "none", ",".join(sorted(mem)), stp)
    if s != last:
        print("%.3f %s" % (time.time(), s), flush=True)
        last = s
    time.sleep(0.01)
