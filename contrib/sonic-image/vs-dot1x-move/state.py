#!/usr/bin/env python3
# one line of a port's VLAN state in APPL_DB, ASIC_DB and the kernel (the VS rig, 2026-12-01)
import sys, subprocess, json
from swsscommon.swsscommon import SonicV2Connector
port = sys.argv[1] if len(sys.argv) > 1 else "Ethernet8"
db = SonicV2Connector(use_unix_socket_path=True)
for n in ("APPL_DB", "ASIC_DB", "COUNTERS_DB", "CONFIG_DB"):
    db.connect(n)
def keys(d, pat): return sorted(db.keys(d, pat) or [])
cfg = [k.split("|")[1] + ("u" if db.get_all("CONFIG_DB", k).get("tagging_mode") == "untagged" else "t") for k in keys("CONFIG_DB", "VLAN_MEMBER|*|" + port)]
appl = [k.split(":")[1] + ("u" if db.get_all("APPL_DB", k).get("tagging_mode") == "untagged" else "t") for k in keys("APPL_DB", "VLAN_MEMBER_TABLE:*:" + port)]
poid = db.get("COUNTERS_DB", "COUNTERS_PORT_NAME_MAP", port)
pa = db.get_all("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_PORT:" + poid)
pvid = pa.get("SAI_PORT_ATTR_PORT_VLAN_ID", "-")
learn = "-"
bp = None
for k in keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:*"):
    a = db.get_all("ASIC_DB", k)
    if a.get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == poid:
        bp = k.split(":", 2)[2]; learn = a.get("SAI_BRIDGE_PORT_ATTR_FDB_LEARNING_MODE", "-").replace("SAI_BRIDGE_PORT_FDB_LEARNING_MODE_", "") + "/" + a.get("SAI_BRIDGE_PORT_ATTR_ADMIN_STATE", "?")
vids = {}
for k in keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_VLAN:*"):
    vids[k.split(":", 2)[2]] = db.get_all("ASIC_DB", k).get("SAI_VLAN_ATTR_VLAN_ID", "?")
mem = []
stp = []
if bp:
    for k in keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:*"):
        a = db.get_all("ASIC_DB", k)
        if a.get("SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID") == bp:
            mem.append(vids.get(a.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID"), "?") + ("u" if "UNTAGGED" in a.get("SAI_VLAN_MEMBER_ATTR_VLAN_TAGGING_MODE", "") else "t"))
    for k in keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_STP_PORT:*"):
        a = db.get_all("ASIC_DB", k)
        if a.get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp:
            stp.append(a.get("SAI_STP_PORT_ATTR_STATE", "?").replace("SAI_STP_PORT_STATE_", "")[:3])
k = subprocess.run(["docker", "exec", "swss", "bridge", "-j", "vlan", "show", "dev", port], capture_output=True, text=True).stdout
kv = []
try:
    for e in json.loads(k or "[]"):
        for v in e.get("vlans", []):
            f = v.get("flags", [])
            kv.append("%d%s%s" % (v["vlan"], "p" if "PVID" in f else "", "u" if "Egress Untagged" in f else "t"))
except ValueError:
    kv = ["?"]
print("cfg=%s appl=%s asic_members=%s pvid=%s bp=%s learn=%s stp=%s kernel=%s" % (",".join(cfg), ",".join(appl), ",".join(sorted(mem)), pvid, bp[-6:] if bp else "none", learn, ",".join(sorted(stp)), ",".join(kv)))
