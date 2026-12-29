#!/usr/bin/env python3
# The run-time VLAN move (radius-vlan spec 4.1) by hand: APPL_DB through ProducerStateTable and the
# kernel bridge, CONFIG_DB untouched; samples ASIC_DB every 10 ms and prints each change.
#   move.py out-first <port> <from vid> <untagged vid> [tagged vid...]  -- old member out, wait, new in
#   move.py in-first  <port> <from vid> <untagged vid> [tagged vid...]  -- new in, then old out
#   move.py back      <port> <hold vid> <untagged vid> [tagged vid...]  -- out-first towards the hold
#   move.py anchored  <port> <from vids, comma> <untagged vid> [tagged vid...] -- ANCHOR tagged in,
#       the old members out, the new in, the anchor out: the bridge port is never empty
import sys, time, subprocess
from swsscommon import swsscommon
from swsscommon.swsscommon import SonicV2Connector
mode, port, unt = sys.argv[1], sys.argv[2], int(sys.argv[4])
olds = [int(v) for v in sys.argv[3].split(",")]
old = olds[0]
ANCHOR = 4092
tagged = [int(v) for v in sys.argv[5:]]
db = SonicV2Connector(use_unix_socket_path=True)
for n in ("ASIC_DB", "COUNTERS_DB"):
    db.connect(n)
appl = swsscommon.DBConnector("APPL_DB", 0, True)
pst = swsscommon.ProducerStateTable(appl, "VLAN_MEMBER_TABLE")
poid = db.get("COUNTERS_DB", "COUNTERS_PORT_NAME_MAP", port)
T0 = time.time()
def snap():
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
                mem.append(vids.get(a.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID"), "?") + ("u" if "UNTAGGED" in a.get("SAI_VLAN_MEMBER_ATTR_VLAN_TAGGING_MODE", "") else "t"))
        for k in db.keys("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_STP_PORT:*") or []:
            if db.get_all("ASIC_DB", k).get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp:
                stp += 1
    return "pvid=%s bp=%s members=%s stp_ports=%d" % (pa.get("SAI_PORT_ATTR_PORT_VLAN_ID", "-"), bp[-6:] if bp else "none", ",".join(sorted(mem)), stp)
last = None
def watch(secs):
    global last
    end = time.time() + secs
    while time.time() < end:
        s = snap()
        if s != last:
            print("%7.3f %s" % (time.time() - T0, s), flush=True)
            last = s
        time.sleep(0.01)
def note(m): print("%7.3f -- %s" % (time.time() - T0, m), flush=True)
def kbr(*a): subprocess.run(["docker", "exec", "swss", "bridge", "vlan"] + list(a) + ["dev", port], check=True)
def out_old():
    note("APPL_DB DEL Vlan%d:%s" % (old, port))
    pst._del("Vlan%d:%s" % (old, port))
def in_new():
    for v in tagged:
        pst.set("Vlan%d:%s" % (v, port), swsscommon.FieldValuePairs([("tagging_mode", "tagged")]))
    pst.set("Vlan%d:%s" % (unt, port), swsscommon.FieldValuePairs([("tagging_mode", "untagged")]))
    note("APPL_DB SET Vlan%d:%s untagged%s" % (unt, port, "".join(", Vlan%d tagged" % v for v in tagged)))
def kernel():
    kbr("add", "vid", str(unt), "pvid", "untagged")
    for v in tagged:
        kbr("add", "vid", str(v))
    kbr("del", "vid", str(old))
    note("kernel: %d pvid untagged%s, %d out" % (unt, "".join(", %d tagged" % v for v in tagged), old))
def wait_for(pred, why, secs=2.0):
    end = time.time() + secs
    while time.time() < end:
        s = snap()
        if pred(s):
            global last
            if s != last:
                print("%7.3f %s" % (time.time() - T0, s), flush=True)
                last = s
            return True
        time.sleep(0.005)
    note("TIMEOUT waiting for " + why); return False
watch(0.05)
if mode == "anchored":
    pst.set("Vlan%d:%s" % (ANCHOR, port), swsscommon.FieldValuePairs([("tagging_mode", "tagged")]))
    note("APPL_DB SET Vlan%d:%s tagged (anchor)" % (ANCHOR, port))
    wait_for(lambda s: "%dt" % ANCHOR in s, "the anchor")
    for v in olds:
        pst._del("Vlan%d:%s" % (v, port))
    note("APPL_DB DEL %s" % ",".join("Vlan%d:%s" % (v, port) for v in olds))
    wait_for(lambda s: "members=%dt " % ANCHOR in s and "pvid=1 " in s, "the old members out")
    in_new()
    wait_for(lambda s: ("pvid=%d " % unt) in s and all(("%dt" % v) in s for v in tagged), "the new members")
    pst._del("Vlan%d:%s" % (ANCHOR, port))
    note("APPL_DB DEL Vlan%d:%s (anchor)" % (ANCHOR, port))
    wait_for(lambda s: ("%dt" % ANCHOR) not in s, "the anchor out")
    watch(0.5)
    kbr("add", "vid", str(unt), "pvid", "untagged")
    for v in tagged:
        kbr("add", "vid", str(v))
    for v in olds:
        if v != unt and v not in tagged:
            kbr("del", "vid", str(v))
    note("kernel moved")
    watch(0.3)
    sys.exit(0)
if mode in ("out-first", "back"):
    out_old(); watch(1.5); in_new()
else:
    in_new(); watch(0.5); out_old()
watch(1.5)
kernel()
watch(1.0)
