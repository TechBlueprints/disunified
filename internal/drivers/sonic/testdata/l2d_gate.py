# disunified-l2d's release gate and settle guard (docs/drivers/sonic.md
# 11.46) against the DX010's boot of 2026-12-03, in simulated time.
#
# The capture (stp-boot-objects-20261203.json, made by
# contrib/sonic-image/vs-stp-hold/stp-boot-objects.py from orchagent's SAI
# recording and the journal of that boot) is the order in which the chip got
# the objects spanning tree needs, with ports and aggregates relabelled. It
# is replayed into a model of ASIC_DB at its recorded times, except what
# orchagent's StpOrch made in answer to l2d (STP instances, STP ports, a
# VLAN's mapping): l2d's writes are queued, and the model's StpOrch takes
# them from the moment the real one first took one (orchagent was busy until
# then), at the real one's rate, and makes a bridge port for a port that has
# none as addStpPort does. Each port's kernel link is the recorded one (a
# port's host interface oper status; an aggregate's link as mstpd saw it),
# and teamd's selection of a member (APPL_DB LAG_MEMBER_TABLE) its
# aggregate's link.
#
# mstpd is modelled from what each port did at that boot, from the moment
# it takes Bridge (or the port links, if later): an edge port (forwarding
# 2-3 s after its link, as recorded) goes edge and forwarding after the same
# time; a port that forwarded on its neighbour's agreement does so 0.27 s
# after its BPDUs can cross the chip (its bridge port, VLAN members and an
# aggregate's members enabled: the recorded agreement came 0.27 s after the
# members were enabled), else at the timers; any other designated port goes
# learning after MaxAge (20 s) and forwarding HelloTime (2 s) later (mstp.c:
# fdWhile starts at MaxAge, forwardDelay = sendRSTP ? HelloTime : FwdDelay).
#
# l2d runs as main() runs it: sync() every SYNC seconds, the gate's look
# every FAST seconds, release_held() and evidence_tick() every turn, and
# each kernel state change reaches on_link while spanning tree is on.
#
# Prints:
#   ADDBRIDGE <t>        when mstpd took Bridge (seconds after the switch create)
#   REQUIRED <t>         when the chip last completed what the ports linked at
#                        that moment need (the model's own reading)
#   PORT <name> role=<edge|agree|timer> link=<t> complete=<t> kfwd=<t> open=<t>
#                        each linked port: its link, since when its chip
#                        objects are complete, its first learning or
#                        forwarding in the kernel after mstpd took Bridge,
#                        its first learning or forwarding written to the chip
#   SETKSTATE <n> STPSTATE <writes>  netlink port-state sets and stp_state writes
#   LOG <line>           l2d's lines about the gate, holds and BPDU counts
#
# Scenarios for the join (11.48): boot-nojoin (the hold removed); noagg (no
# aggregate links); lpo (loop protection alone); bpduguard and leave (a
# plain port another hold keeps down); kill-gate, kill-started (l2d killed
# in the gate, and after mstpd started, and started again); slowport
# (orchagent takes the ports' admin writes 40 s late, so the plain ports
# link before the hold reaches the chip) and slowport-nowait (the same with
# the gate not waiting for the hold); swss-leave (a swss restart after the
# leave, the far ends still there, the new Bridge 4 s after PortInitDone)
# and swss-leave-old (the same with a hold released before the gate). Each prints, per plain port:
#   PLAIN <name> early=<carrier ups between l2d's first pass and mstpd's start>
#         first=<first carrier up after l2d's first pass> bpdu=<mstpd's first
#         BPDU on it> attook=<up|down at mstpd's start> after=<first carrier
#         up after mstpd's start>
# and MEMBERDOWN for an aggregate member written down, MARKER for the join's
# marker at the end.
#
# Scenarios: boot; boot-nogate (the gate removed: mstpd at once); boot-noguard
# (the settle guard removed); deadline (one aggregate's members never enabled
# in the chip); adopt (the boot, then a fresh l2d with mstpd running, as an
# update restarts it); swss (the boot, then swss restarts: a new Bridge, the
# chip rebuilt in the boot's order, mstpd running without the bridge).
#
# usage: python3 l2d_gate.py <l2d.py> <capture.json> <scenario> <tmpdir>
import collections
import fnmatch
import importlib.util
import json
import os
import sys
import types


class _Stub(object):
    def __init__(self, *args, **kwargs):
        self.args = args

    def __getattr__(self, name):
        return lambda *args, **kwargs: None


sw = types.ModuleType("swsscommon.swsscommon")
for name in ("DBConnector", "ProducerStateTable", "Table", "SubscriberStateTable", "Select", "FieldValuePairs"):
    setattr(sw, name, _Stub)
pkg = types.ModuleType("swsscommon")
pkg.swsscommon = sw
sys.modules["swsscommon"], sys.modules["swsscommon.swsscommon"] = pkg, sw

spec = importlib.util.spec_from_file_location("l2d", sys.argv[1])
l2d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(l2d)
cap = json.load(open(sys.argv[2]))
scenario, tmp = sys.argv[3], sys.argv[4]
l2d.STP_RETIRED = os.path.join(tmp, "stp-retired")
l2d.STP_REPAIR = os.path.join(tmp, "stp-repair")
l2d.JOIN_MARK = os.path.join(tmp, "join")
l2d.LEAVE_MARK = os.path.join(tmp, "leave")

A = "ASIC_STATE:SAI_OBJECT_TYPE_"
DT = 0.01
clock = [0.0]
events = []  # (time, seq, fn)


def at(t, fn):
    events.append((t, len(events), fn))
    events.sort(key=lambda e: (e[0], e[1]))


def run_events():
    while events and events[0][0] <= clock[0] + 1e-9:
        _, _, fn = events.pop(0)
        fn()


def name(label):
    return ("PortChannel_" if label.startswith("lag") else "Ethernet_") + label


# --- the capture ---------------------------------------------------------
dbs = {n: {} for n in ("CONFIG_DB", "APPL_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB")}
ev = cap["events"]
hold_oid = next(e[3] for e in ev if e[2] == "STP" and e[1] == "c")  # made before any VLAN: the holding instance
vid_of = {e[3]: int(e[4]["SAI_VLAN_ATTR_VLAN_ID"]) for e in ev if e[2] == "VLAN" and e[1] == "c"}
bp_label = {}  # bridge port oid -> its port's label (the recording's)
for e in ev:
    if e[2] == "BRIDGE_PORT" and e[1] == "c" and e[4].get("SAI_BRIDGE_PORT_ATTR_TYPE") == "SAI_BRIDGE_PORT_TYPE_PORT":
        bp_label[e[3]] = e[4]["SAI_BRIDGE_PORT_ATTR_PORT_ID"]
bp_of_label = {lb: oid for oid, lb in bp_label.items()}
cfg_vids = collections.defaultdict(set)
for e in ev:
    if e[2] == "VLAN_MEMBER" and e[1] == "c":
        v, b = e[4].get("SAI_VLAN_MEMBER_ATTR_VLAN_ID"), e[4].get("SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID")
        if v in vid_of and b in bp_label:
            cfg_vids[bp_label[b]].add(vid_of[v])
lag_members = collections.defaultdict(list)
for e in ev:
    if e[2] == "LAG_MEMBER" and e[1] == "c":
        lag_members[e[4]["SAI_LAG_MEMBER_ATTR_LAG_ID"]].append(e[4]["SAI_LAG_MEMBER_ATTR_PORT_ID"])
brif = sorted(cfg_vids)  # the kernel Bridge's members: every port in a VLAN
labels = sorted(set(brif) | {m for ms in lag_members.values() for m in ms})
first_stp = min(e[0] for e in ev if e[2] == "STP_PORT")  # orchagent's StpOrch free from here
n_stp = sum(1 for e in ev if e[2] == "STP_PORT" and e[1] == "c")
last_stp = max(e[0] for e in ev if e[2] == "STP_PORT" and e[1] == "c")
STP_COST = (last_stp - first_stp) / (n_stp + len(vid_of))  # seconds per StpOrch item, as recorded
l2d_start = next(t for t, what in cap["l2d"] if what == "started")
link_times = {lb: [tuple(x) for x in v] for lb, v in cap["kernel_link"].items()}


def classify(lb):
    """What the port did at that boot, from mstpd's own lines: edge, agree, timer."""
    st = cap["mstpd"].get(lb, [])
    learn = next((t for t, s in st if s == "learning"), None)
    fwd = next((t for t, s in st if s == "forwarding"), None)
    up = next((t for t, s in link_times.get(lb, []) if s == "up"), None)
    if learn is None or fwd is None or up is None:
        return None, None
    began = max(up, min(t for t, s in st))  # mstpd had the port from its link or its own start
    if fwd - learn > 0.5:
        return "timer", None
    if fwd - began <= 3.5:
        return "edge", fwd - began
    return "agree", None


roles = {lb: classify(lb) for lb in brif}


def reset_dbs(base):
    """CONFIG_DB as the boot's, the rest as orchagent leaves them at a boot."""
    for n in dbs:
        dbs[n].clear()
    for v in sorted(set(vid_of.values())):
        dbs["CONFIG_DB"]["VLAN|Vlan%d" % v] = {"vlanid": str(v)}
    for lb, vs in cfg_vids.items():
        for v in vs:
            dbs["CONFIG_DB"]["VLAN_MEMBER|Vlan%d|%s" % (v, name(lb))] = {"tagging_mode": "untagged"}
    for lag, ms in lag_members.items():
        for m in ms:
            dbs["CONFIG_DB"]["PORTCHANNEL_MEMBER|%s|%s" % (name(lag), name(m))] = {}
    dbs["CONFIG_DB"]["STP_EXTERNAL|GLOBAL"] = {"hold": "enabled"}
    dbs["APPL_DB"]["PORT_TABLE:PortInitDone"] = {"lanes": "0"}
    dbs["COUNTERS_DB"]["COUNTERS_PORT_NAME_MAP"] = {}
    dbs["COUNTERS_DB"]["COUNTERS_LAG_NAME_MAP"] = {}
    for lb in labels:
        if not lb.startswith("lag"):
            dbs["CONFIG_DB"]["PORT|" + name(lb)] = {"admin_status": "up"}
            dbs["APPL_DB"]["PORT_TABLE:" + name(lb)] = {"admin_status": "up", "lanes": "0", "oper_status": "down"}
            dbs["ASIC_DB"][A + "PORT:" + lb] = {"SAI_PORT_ATTR_ADMIN_STATE": "true"}
            dbs["STATE_DB"]["PORT_TABLE|" + name(lb)] = {"state": "ok"}
            dbs["COUNTERS_DB"]["COUNTERS_PORT_NAME_MAP"][name(lb)] = lb


# --- orchagent and the chip ----------------------------------------------
orch = {"from": 0.0, "busy": 0.0, "queue": collections.deque(), "seq": [0x9000], "inst": {}}
drop = set()  # event indexes a scenario leaves out


def new_oid(kind):
    orch["seq"][0] += 1
    return "oid:0x%s%010x" % (kind, orch["seq"][0])


def asic(cls):
    return {k[len(A) + len(cls) + 1:]: h for k, h in dbs["ASIC_DB"].items() if k.startswith(A + cls + ":")}


def bp_of(lb):
    for oid, h in asic("BRIDGE_PORT").items():
        if h.get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == lb:
            return oid
    return None


def vlan_oid(vid):
    for oid, h in asic("VLAN").items():
        if h.get("SAI_VLAN_ATTR_VLAN_ID") == str(vid):
            return oid
    return None


def replay(e):
    t, op, cls, oid, a = e
    key = A + cls + ":" + oid
    if cls == "STP":
        if oid == hold_oid and op == "c":
            dbs["ASIC_DB"][key] = {}
            dbs["STATE_DB"].setdefault("STP_TABLE|GLOBAL", {})["hold_instance"] = hold_oid
        return  # the others are StpOrch's answers to l2d: modelled below
    if cls == "STP_PORT":
        return
    if cls == "VLAN" and op == "s":
        if a.get("SAI_VLAN_ATTR_STP_INSTANCE") == hold_oid and key in dbs["ASIC_DB"]:
            dbs["ASIC_DB"][key]["SAI_VLAN_ATTR_STP_INSTANCE"] = hold_oid
        return
    if cls == "BRIDGE_PORT" and op == "c" and bp_of(a.get("SAI_BRIDGE_PORT_ATTR_PORT_ID")):
        return  # StpOrch made it already (addStpPort)
    if cls == "LAG" and op == "c":
        dbs["APPL_DB"]["LAG_TABLE:" + name(oid)] = {"admin_status": "up"}
        dbs["STATE_DB"]["LAG_TABLE|" + name(oid)] = {"state": "ok"}
        dbs["COUNTERS_DB"]["COUNTERS_LAG_NAME_MAP"][name(oid)] = oid
    if op == "c":
        dbs["ASIC_DB"][key] = dict(a)
    elif op == "s":
        dbs["ASIC_DB"].setdefault(key, {}).update(a)
    elif op == "r":
        dbs["ASIC_DB"].pop(key, None)


def stporch_take(item):
    """One APPL_DB write of l2d's, as StpOrch takes it. False: not yet."""
    table, op, key, fvs = item
    if table == "STP_PORT_STATE_TABLE":
        nm, vid = key.rsplit(":", 1)
        lb = nm.split("_", 1)[1]
        vid = int(vid)
        inst = orch["inst"]
        if op == "DEL":
            if vid in inst:
                bp = bp_of(lb)
                for k, h in list(asic("STP_PORT").items()):
                    if h.get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp and h.get("SAI_STP_PORT_ATTR_STP") == inst[vid]:
                        del dbs["ASIC_DB"][A + "STP_PORT:" + k]
            return True
        if vid not in inst:
            inst[vid] = new_oid("10")
            dbs["ASIC_DB"][A + "STP:" + inst[vid]] = {}
        bp = bp_of(lb)
        if bp is None:  # addStpPort makes the bridge port
            bp = bp_of_label.get(lb) or new_oid("3a")
            dbs["ASIC_DB"][A + "BRIDGE_PORT:" + bp] = {"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_PORT",
                                                      "SAI_BRIDGE_PORT_ATTR_PORT_ID": lb}
        state = {"0": "BLOCKING", "1": "BLOCKING", "2": "BLOCKING", "3": "LEARNING", "4": "FORWARDING"}[fvs["state"]]
        for k, h in asic("STP_PORT").items():
            if h.get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp and h.get("SAI_STP_PORT_ATTR_STP") == inst[vid]:
                h["SAI_STP_PORT_ATTR_STATE"] = "SAI_STP_PORT_STATE_" + state
                return True
        dbs["ASIC_DB"][A + "STP_PORT:" + new_oid("2e")] = {"SAI_STP_PORT_ATTR_BRIDGE_PORT": bp,
                                                          "SAI_STP_PORT_ATTR_STP": inst[vid],
                                                          "SAI_STP_PORT_ATTR_STATE": "SAI_STP_PORT_STATE_" + state}
        return True
    if table == "STP_VLAN_INSTANCE_TABLE":
        vid = int(key[4:])
        vo = vlan_oid(vid)
        if vo is None:
            return False
        if op == "SET":
            n = int(fvs["stp_instance"])
            if n not in orch["inst"]:
                orch["inst"][n] = new_oid("10")
                dbs["ASIC_DB"][A + "STP:" + orch["inst"][n]] = {}
            dbs["ASIC_DB"][A + "VLAN:" + vo]["SAI_VLAN_ATTR_STP_INSTANCE"] = orch["inst"][n]
            dbs["APPL_DB"]["STP_VLAN_INSTANCE_TABLE:" + key] = dict(fvs)
        else:
            dbs["ASIC_DB"][A + "VLAN:" + vo]["SAI_VLAN_ATTR_STP_INSTANCE"] = hold_oid
        return True
    return True


def orch_tick():
    """StpOrch works its queue from orch["from"], one item per STP_COST."""
    if clock[0] < orch["from"]:
        return
    q = orch["queue"]
    tries = len(q)
    while q and orch["busy"] <= clock[0] + 1e-9 and tries > 0:
        item = q.popleft()
        tries -= 1
        if stporch_take(item):
            orch["busy"] = max(orch["busy"], clock[0]) + (STP_COST if item[0] == "STP_PORT_STATE_TABLE" else STP_COST)
        else:
            q.append(item)


ORCH_PORT = 0.3  # seconds before orchagent takes a PORT_TABLE write (busy at a boot)
ORCH_PORT_SLOW = 40.0  # slowport: orchagent takes the ports' writes 40 s late (the plain ports link first)
TRAIN = 1.0  # seconds a port takes to link once admin up with its far end there


def port_write(key, fvs):
    """A PORT_TABLE write through the producer: pending in _PORT_TABLE (a
    later write of the key replaces it), taken by orchagent ORCH_PORT later."""
    pend = dbs["APPL_DB"].setdefault("_PORT_TABLE:" + key, {})
    pend.update(dict(fvs))
    port_writes.append((clock[0], key, dict(fvs).get("admin_status")))

    def take():
        row = dbs["APPL_DB"].pop("_PORT_TABLE:" + key, None)
        if row is None:
            return
        dbs["APPL_DB"].setdefault("PORT_TABLE:" + key, {}).update(row)
        if "admin_status" in row:
            dbs["ASIC_DB"].setdefault(A + "PORT:" + key.split("_", 1)[1], {})["SAI_PORT_ATTR_ADMIN_STATE"] = \
                "true" if row["admin_status"] == "up" else "false"
        carrier_check(key)
    at(clock[0] + (ORCH_PORT_SLOW if scenario.startswith("slowport") else ORCH_PORT), take)


class Producer(object):
    def __init__(self, table):
        self.table = table

    def set(self, key, fvs):
        if self.table == "PORT_TABLE":
            port_write(key, fvs)
            return
        if self.table == "STP_PORT_STATE_TABLE":
            dbs["APPL_DB"]["%s:%s" % (self.table, key)] = dict(fvs)
            writes.append((clock[0], key, dict(fvs)["state"]))
        if self.table.startswith("STP_"):
            orch["queue"].append((self.table, "SET", key, dict(fvs)))

    def _del(self, key):
        dbs["APPL_DB"].pop("%s:%s" % (self.table, key), None)
        if self.table.startswith("STP_"):
            orch["queue"].append((self.table, "DEL", key, {}))


class Raw(object):
    def __init__(self, table):
        self.table = table

    def _del(self, key):
        dbs["APPL_DB"].pop("%s:%s" % (self.table, key), None)


class Row(object):
    def __init__(self, db, table, sep):
        self.db, self.table, self.sep = db, table, sep

    def set(self, key, fvs):
        dbs[self.db].setdefault(self.table + self.sep + key, {}).update(dict(fvs))

    def _del(self, key):
        dbs[self.db].pop(self.table + self.sep + key, None)


# --- the kernel and mstpd -------------------------------------------------
kernel = {}  # name -> BR_STATE_*
link = set()
stp_state = ["0"]
setk = [0]
stp_writes = []
writes = []  # (time, "<port>:<vid>", stporch state) l2d wrote to APPL_DB
sysd = os.path.join(tmp, "sys")
os.makedirs(os.path.join(sysd, "Bridge", "bridge"))
open(os.path.join(sysd, "Bridge", "ifindex"), "w").write("4\n")
hook = os.path.join(tmp, "bridge-stp")
open(hook, "w").write("#!/bin/sh\nexit 0\n")
os.chmod(hook, 0o755)
l2d.SYS, l2d.HOOK = sysd, hook
os.makedirs(os.path.join(sysd, "Bridge", "brif"))


def write_stp_state():
    open(os.path.join(sysd, "Bridge", "bridge", "stp_state"), "w").write(stp_state[0] + "\n")


def wr(path, value):
    if path.endswith("/bridge/stp_state"):
        stp_writes.append(value)
        stp_state[0] = "2" if value == "1" else value  # the hook answers 0: user space
        if stp_state[0] == "0":
            for p in kernel:
                if p in link or p == "dummy":
                    kernel[p] = 3
        write_stp_state()
        return
    open(path, "w").write(value)


l2d.wr = wr


def set_kstate(p, s):
    setk[0] += 1
    if stp_state[0] == "2" and p in link and p in kernel:
        kernel[p] = s
        return True
    return False


l2d.set_kstate = set_kstate
l2d.linked = lambda p: p in link
l2d.bridge_ports = lambda: sorted(list(kernel))
l2d.in_bridge = lambda p: p in kernel
l2d.kstate = lambda p: kernel.get(p)
l2d.run = lambda *a, **k: types.SimpleNamespace(stdout="", stderr="", returncode=0)
CONF = {"stp": {"enabled": True, "version": "rstp", "priority": 4096, "ports": {}},
        "loop_guard": {"enabled": False, "threshold": 10, "interval": 5, "hold": 150, "ports": set()},
        "dhcp_rate": None, "mac_lock": {"ports": {}}, "dot1x": {}}
l2d.load_conf = lambda raw=None: CONF


class Mstpd(object):
    """mstpd as each port behaved at that boot (see the top)."""

    def __init__(self):
        self.up = False
        self.bridged = False
        self.took = None  # when it took Bridge
        self.addbridge = 0
        self.edge = set()
        self.tx = collections.Counter()
        self.gen = 0
        self.guarded = set()  # ports whose BPDU guard has tripped (mstpd reports the error)

    def running(self):
        return self.up

    def start(self):
        self.up = True
        return True

    def stop(self):
        self.up = self.bridged = False

    def has_bridge(self):
        return self.up and self.bridged

    def ctl(self, *args):
        if args[:2] == ("addbridge", "Bridge"):
            self.addbridge += 1
            self.bridged, self.took = True, clock[0]
            self.gen += 1
            self.edge.clear()
            for p in sorted(kernel):
                if p != "dummy" and p in link:
                    set_kernel(p, 4)
                    self.port_up(p)
                    bpdu_at.setdefault(p, clock[0])
        return True

    def port_up(self, p):
        """mstpd's timers for the port start now (its link, or mstpd's start)."""
        if not self.bridged:
            return
        gen, began = self.gen, clock[0]
        lb = p.split("_", 1)[1]
        role, edge_after = roles.get(lb, (None, None))

        def go(state, edge=False):
            if self.gen != gen or p not in link:
                return
            if edge:
                self.edge.add(p)
            set_kernel(p, state)
        if role == "edge":
            at(began + edge_after, lambda: (go(2, True), go(3, True)))
            return
        at(began + 20, lambda: go(2))
        at(began + 22, lambda: go(3))
        if role == "agree":
            def look():
                if self.gen != gen or p not in link or kernel.get(p) == 3:
                    return
                if crossing(lb):
                    at(clock[0] + 0.27, lambda: (go(2), go(3)))
                else:
                    at(clock[0] + 0.05, look)
            at(began, look)

    def bridge(self):
        return {"force-protocol-version": "rstp", "bridge-id": "1.000.02:00:00:00:00:01"} if self.bridged else {}

    def ports(self):
        out = []
        for p in sorted(kernel):
            if p == "dummy" or not self.bridged:
                continue
            out.append({"port": p, "oper-edge-port": "yes" if p in self.edge else "no",
                        "num-rx-bpdu": 0, "num-tx-bpdu": int((clock[0] - self.took) / 2) + 1 if p in link else 0,
                        "role": "Designated", "state": {3: "forwarding", 2: "learning"}.get(kernel.get(p), "discarding"),
                        "bpdu-guard-port": "yes" if p in self.guarded else "no",
                        "bpdu-guard-error": "yes" if p in self.guarded else "no"})
        return out

    def json(self, *args):
        if args[:1] == ("showportdetail",) and len(args) == 3:
            for d in self.ports():
                if d["port"] == args[2]:
                    return d
        return None


mstp = Mstpd()


def set_kernel(p, s):
    if kernel.get(p) == s:
        return
    kernel[p] = s
    if d.stp_on:
        d.on_link(l2d.RTM_NEWLINK, p, None, s)
    if s in (2, 3) and mstp.bridged:
        kfwd.setdefault(p, clock[0])


# A front port's carrier: its far end there (the recorded link) and its
# admin state up in the chip, TRAIN seconds after both.
far = set()  # labels whose far end is there
carrier = collections.defaultdict(list)  # name -> [(t, up)]
bpdu_at = {}  # name -> mstpd's first BPDU on it after it took Bridge (its link-up or the start)
port_writes = []  # (t, port, admin) through the producer
train = {}  # name -> the generation of its training


def admin_up(p):
    return dbs["APPL_DB"].get("PORT_TABLE:" + p, {}).get("admin_status") == "up"


def carrier_check(p):
    lb = p.split("_", 1)[1]
    if lb.startswith("lag") or lb not in labels:
        return
    want = lb in far and admin_up(p)
    if not want:
        train.pop(p, None)
        if p in link or (carrier[p] and carrier[p][-1][1]):
            carrier[p].append((clock[0], False))
            dbs["APPL_DB"]["PORT_TABLE:" + p]["oper_status"] = "down"
            lag_member_link(lb, False)
            if p in link:
                link_event_k(p, False)
        return
    if p in link or p in train:
        return
    gen = train[p] = object()

    def up():
        if train.get(p) is not gen:
            return
        del train[p]
        carrier[p].append((clock[0], True))
        dbs["APPL_DB"]["PORT_TABLE:" + p]["oper_status"] = "up"
        lag_member_link(lb, True)
        link_event_k(p, True)
    at(clock[0] + TRAIN, up)


def lag_member_link(lb, up):
    pass  # an aggregate's link is the recorded one (its members stay up)


def link_event(lb, up):
    p = name(lb)
    if not lb.startswith("lag") and lb in labels:
        (far.add if up else far.discard)(lb)
        if up:
            train.pop(p, None)
            if admin_up(p):
                # the recorded link time is the training's end
                carrier[p].append((clock[0], True))
                dbs["APPL_DB"]["PORT_TABLE:" + p]["oper_status"] = "up"
                link_event_k(p, True)
            return
        carrier_check(p)
        return
    link_event_k(p, up)


def link_event_k(p, up):
    if up:
        link.add(p)
        if p in kernel:
            set_kernel(p, 3 if stp_state[0] == "0" else 4)
            mstp.port_up(p)
            if mstp.bridged:
                bpdu_at.setdefault(p, clock[0])
    else:
        link.discard(p)
        if p in kernel:
            set_kernel(p, 0)


# --- the model's own view of the chip, for the assertions ------------------
complete_at = {}  # label -> since when its objects are complete (None: not)
kfwd = {}  # name -> first learning/forwarding in the kernel after mstpd took Bridge


def chip_sets():
    bps = {h.get("SAI_BRIDGE_PORT_ATTR_PORT_ID"): oid for oid, h in asic("BRIDGE_PORT").items()}
    vlans = {h.get("SAI_VLAN_ATTR_VLAN_ID"): (oid, h.get("SAI_VLAN_ATTR_STP_INSTANCE")) for oid, h in asic("VLAN").items()}
    members = {(h.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID"), h.get("SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID"))
               for h in asic("VLAN_MEMBER").values()}
    lagm = {(h.get("SAI_LAG_MEMBER_ATTR_LAG_ID"), h.get("SAI_LAG_MEMBER_ATTR_PORT_ID"))
            for h in asic("LAG_MEMBER").values()
            if h.get("SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE") != "true" and h.get("SAI_LAG_MEMBER_ATTR_EGRESS_DISABLE") != "true"}
    return bps, vlans, members, lagm


def crossing(lb, sets=None):
    """The port's frames cross the chip: bridge port, VLAN members, an
    aggregate's selected members enabled."""
    bps, vlans, members, lagm = sets or chip_sets()
    bp = bps.get(lb)
    if not bp:
        return False
    for v in cfg_vids.get(lb, ()):
        if ((vlans.get(str(v)) or (None,))[0], bp) not in members:
            return False
    if lb.startswith("lag"):
        if name(lb) not in link:
            return False
        for m in lag_members[lb]:
            if (lb, m) not in lagm:
                return False
    return True


def global_complete(sets):
    if not any(h.get("SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE") == "SAI_HOSTIF_TRAP_TYPE_STP" for h in asic("HOSTIF_TRAP").values()):
        return False
    vlans = sets[1]
    for v in set(vid_of.values()):
        inst = (vlans.get(str(v)) or (None, None))[1]
        if not inst or inst == hold_oid:
            return False
    return len(asic("STP_PORT")) >= len(brif) * len(set(vid_of.values()))


glob_at = [None]
seen = [-1.0]


def observe():
    if clock[0] - seen[0] < 0.1 - 1e-9:
        return
    seen[0] = clock[0]
    sets = chip_sets()
    for lb in brif:
        if crossing(lb, sets):
            if complete_at.get(lb) is None:
                complete_at[lb] = clock[0]
        else:
            complete_at[lb] = None
    if global_complete(sets):
        if glob_at[0] is None:
            glob_at[0] = clock[0]
    else:
        glob_at[0] = None


# --- the run ---------------------------------------------------------------
logs = []
l2d.log = lambda msg, prio=None: logs.append((clock[0], prio, msg))


def sleep(s):  # l2d's own waits: time passes, orchagent keeps working
    end = clock[0] + s
    while clock[0] < end - 1e-9:
        clock[0] = min(end, clock[0] + DT)
        run_events()
        orch_tick()
        observe()


l2d.time = types.SimpleNamespace(time=lambda: clock[0], sleep=sleep, strftime=lambda *a: "")


def new_l2d():
    x = l2d.L2d()
    db = x.db
    db.appl, db.cfg, db.state, db.asic, db.counters = "APPL_DB", "CONFIG_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB"
    db.keys = lambda conn, pattern: sorted(k for k in dbs[conn] if fnmatch.fnmatchcase(k, pattern))
    db.hgetall = lambda conn, key: dict(dbs[conn].get(key, {}))
    db.port_pst, db.vlan_pst, db.flush_pst = Producer("STP_PORT_STATE_TABLE"), Producer("STP_VLAN_INSTANCE_TABLE"), \
        Producer("STP_FASTAGEING_FLUSH_TABLE")
    db.vlan_tbl_pst, db.ifport_pst = Producer("VLAN_TABLE"), Producer("PORT_TABLE")
    db.port_raw, db.vlan_raw, db.flush_raw = Raw("STP_PORT_STATE_TABLE"), Raw("STP_VLAN_INSTANCE_TABLE"), \
        Raw("STP_FASTAGEING_FLUSH_TABLE")
    db.st_bridge, db.st_port = Row("STATE_DB", "DUI_STP_TABLE", "|"), Row("STATE_DB", "DUI_STP_PORT_TABLE", "|")
    db.st_guard, db.st_bpdu = Row("STATE_DB", "DUI_LOOP_GUARD_TABLE", "|"), Row("STATE_DB", "DUI_BPDU_GUARD_TABLE", "|")
    db.st_recover = Row("STATE_DB", "DUI_PORT_RECOVERY", "|")
    db.hold_cfg = Row("CONFIG_DB", "STP_EXTERNAL", "|")
    db.copp, db.copp_group = Row("CONFIG_DB", "COPP_TRAP", "|"), Row("CONFIG_DB", "COPP_GROUP", "|")
    l2d.put = lambda table, key, pairs: table.set(key, pairs)
    x.mstp = mstp
    x.dhcp = types.SimpleNamespace(configure=lambda c: None)
    x.detectors = []
    x.dot1x = types.SimpleNamespace(swss_restarted=lambda: None, moves=[])
    x.gateway_port = lambda: ""
    return x


def boot_at(base, skip=()):
    """A boot's chip and links, the capture's times from `base`."""
    for i, e in enumerate(ev):
        if i not in skip:
            at(base + e[0], (lambda e: lambda: replay(e))(e))
    for lb, ch in link_times.items():
        for t, s in ch:
            at(base + t, (lambda lb, s: lambda: link_event(lb, s == "up"))(lb, s))
            if lb.startswith("lag") and s == "up":  # teamd selected its members
                def sel(lb=lb):
                    for m in lag_members[lb]:
                        dbs["APPL_DB"]["LAG_MEMBER_TABLE:%s:%s" % (name(lb), name(m))] = {"status": "enabled"}
                at(base + t, sel)
    orch["from"] = base + first_stp
    orch["busy"] = 0.0

    def portmgrd():
        # portmgrd copies CONFIG_DB's admin state into APPL_DB for every port
        # (at a boot, as its config arrives): a hold must put them down again
        for lb in labels:
            if not lb.startswith("lag"):
                port_write(name(lb), [("admin_status", "up")])
    at(base + l2d_start + 2.0, portmgrd)


loop = {"nxt": 0.0, "fast": 0.0}


def turn(x):
    """One turn of main()'s loop."""
    now = clock[0]
    if now >= loop["nxt"] or x.reload or x.resync:
        x.resync = False
        x.sync()
        loop["nxt"] = clock[0] + l2d.SYNC
        loop["fast"] = clock[0] + l2d.FAST
    elif x.stp_on and x.fast and now >= loop["fast"]:
        if stp_state[0] == "2":
            x.sync_stp()
        else:
            loop["nxt"] = 0.0
        loop["fast"] = clock[0] + l2d.FAST
    elif getattr(x, "gate", None) is not None and now >= loop["fast"]:
        x.stp_on = x.stp_up()
        loop["fast"] = clock[0] + l2d.FAST
    if hasattr(x, "release_held"):
        x.release_held()
        x.evidence_tick()
    if getattr(x, "join", None) is not None:
        x.join_tick()


def run_until(t, x, started_at=0.0):
    while clock[0] < t - 1e-9:
        if clock[0] >= started_at:
            turn(x)
        clock[0] += DT
        run_events()
        orch_tick()
        observe()


reset_dbs(0.0)
for lb in brif:
    kernel[name(lb)] = 0
    os.makedirs(os.path.join(sysd, "Bridge", "brif", name(lb)))
kernel["dummy"] = 3
write_stp_state()
skip = set()
GUARDED = "p15"  # a plain port that links early (an edge port at that boot)
if scenario == "noagg":
    link_times = {lb: v for lb, v in link_times.items() if not lb.startswith("lag")}
if scenario == "deadline":
    # one aggregate's members never enabled in the chip
    lag = sorted(lag_members)[-1]
    skip = {i for i, e in enumerate(ev) if e[2] == "LAG_MEMBER" and e[1] == "s" and
            e[4].get("SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE", e[4].get("SAI_LAG_MEMBER_ATTR_EGRESS_DISABLE")) == "false" and
            any(x[3] == e[3] and x[4].get("SAI_LAG_MEMBER_ATTR_LAG_ID") == lag for x in ev if x[2] == "LAG_MEMBER" and x[1] == "c")}
boot_at(0.0, skip)
d = new_l2d()
if scenario == "boot-nogate":
    def nogate():
        if d.gate is None and not d.gate_begin():
            return False
        d.sync_stp(gated=True)
        return d.stp_start(adopted=False)
    d.gate_step = nogate
if scenario == "boot-noguard":
    d.unsettled = lambda p: None
if scenario == "boot-nojoin":
    d.join_take = lambda: None
if scenario == "slowport-nowait":
    # the gate does not wait for the hold to reach the chip
    real_check = d.chip_check
    def no_wait():
        complete, missing, sig, counts = real_check()
        missing = [m for m in missing if not m.startswith("the join's ports")]
        return not missing, missing, sig, counts
    d.chip_check = no_wait
if scenario == "noagg":
    pass  # the aggregates' links were left out of the boot (above)
if scenario == "lpo":
    # loop protection alone: no spanning tree, no gate, no hold
    CONF["stp"]["enabled"] = False
    CONF["loop_guard"]["enabled"] = True
if scenario == "bpduguard":
    # a plain port BPDU guard holds since before the boot's l2d (its row
    # survives in STATE_DB): it stays down when the join lets the others go
    dbs["STATE_DB"]["DUI_BPDU_GUARD_TABLE|" + name(GUARDED)] = {"state": "held", "since": "x"}
    mstp.guarded.add(name(GUARDED))
    d.adopt_guard_state()
if scenario == "leave":
    # a leave under way on the same syncd (its stop not yet come) holds a
    # plain port: the join's release leaves it down
    l2d.syncd_id = lambda: "101:5000"
    l2d.write_mark({"time": l2d_start - 1.0, "why": "stop", "syncd": "101:5000", "ports": [name(GUARDED)]})
end = 200.0 if scenario == "deadline" else 160.0 if scenario.startswith("slowport") else 100.0
if scenario in ("kill-gate", "kill-started"):
    # l2d killed (SIGKILL: nothing undone) and started again: in the gate,
    # or after mstpd started and before the release
    if scenario == "kill-gate":
        run_until(l2d_start + 10.0, d, started_at=l2d_start)
    else:
        while mstp.took is None:
            run_until(clock[0] + 0.1, d, started_at=l2d_start)
        run_until(clock[0] + 3.0, d)
    print("KILLED %.2f" % clock[0])
    d = new_l2d()
    loop["nxt"] = 0.0
    run_until(end, d)
else:
    run_until(end, d, started_at=l2d_start)
mark = clock[0]
took = mstp.took


def report(since, took, label=""):
    print("ADDBRIDGE%s %.2f" % (label, took if took is not None else -1))
    linked_then = [lb for lb in brif if took is not None and linked_at(lb, took, since)]
    req = max([complete_at_hist.get(lb, -1) for lb in linked_then] + [glob_hist[0] or -1]) if took is not None else -1
    print("REQUIRED%s %.2f" % (label, req))
    for lb in brif:
        p = name(lb)
        ups = [t + since for t, s in link_times.get(lb, []) if s == "up"]
        if not ups:
            continue
        op = next((t for t, k, s in writes if t >= since and k.startswith(p + ":") and s in ("3", "4")), None)
        print("PORT %s role=%s link=%.2f complete=%s kfwd=%s open=%s" % (
            p, roles.get(lb, (None,))[0], ups[0], fmt(complete_hist.get(lb)), fmt(kfwd_hist.get(p)), fmt(op)))


def linked_at(lb, t, since):
    """The port had link at t in the model: an aggregate by its recorded link,
    a front port by its carrier (its admin state counts)."""
    if lb.startswith("lag"):
        return any(x + since <= t and s == "up" for x, s in link_times.get(lb, []))
    last = [up for x, up in carrier[name(lb)] if since <= x <= t]
    return bool(last) and last[-1]


def join_report(since, took):
    """Each plain port: carrier up while the hold should keep it dark (after
    l2d's first pass, before mstpd took Bridge), its first carrier after
    that, and mstpd's first BPDU on it; the aggregate members taken down;
    the hold's lines."""
    hold_t = since + l2d_start + 0.5 if since == 0.0 else since
    for lb in brif:
        if lb.startswith("lag"):
            continue
        p = name(lb)
        if not any(s == "up" for _, s in link_times.get(lb, [])):
            continue
        early = [x for x, up in carrier[p] if up and hold_t <= x < (took if took is not None else 1e9)]
        first = next((x for x, up in carrier[p] if up and x >= hold_t), None)
        after = next((x for x, up in carrier[p] if up and took is not None and x >= took), None)
        print("PLAIN %s early=%s first=%s bpdu=%s attook=%s after=%s" % (
            p, ",".join("%.2f" % x for x in early) or "-", fmt(first), fmt(bpdu_at.get(p)),
            "up" if took is not None and linked_at(lb, took, since) else "down", fmt(after)))
    members = {name(m) for ms in lag_members.values() for m in ms}
    for t, k, a in port_writes:
        if t >= since and k in members and a == "down":
            print("MEMBERDOWN %s %.2f" % (k, t))


def fmt(t):
    return "%.2f" % t if t is not None else "-"


# the assertions' view at the end of a run: when each port's objects were
# last completed, and when the global picture was
complete_at_hist = {}
complete_hist = {}
kfwd_hist = {}
glob_hist = [None]


def freeze(took):
    complete_hist.clear()
    complete_hist.update({lb: t for lb, t in complete_at.items() if t is not None})
    complete_at_hist.clear()
    complete_at_hist.update(complete_hist)
    kfwd_hist.clear()
    kfwd_hist.update(kfwd)
    glob_hist[0] = glob_at[0]


freeze(took)
if scenario in ("boot", "boot-nogate", "boot-noguard", "deadline", "boot-nojoin", "noagg", "lpo", "bpduguard",
                "leave", "kill-gate", "kill-started", "slowport", "slowport-nowait"):
    report(0.0, took)
    join_report(0.0, took)
elif scenario == "adopt":
    # an update restarts l2d: a fresh one finds mstpd running with Bridge
    before = {k: s for (t, k, s) in writes}
    n_writes, n_setk, n_stp = len(writes), setk[0], len(stp_writes)
    adds = mstp.addbridge
    logs[:] = []
    d2 = new_l2d()
    loop["nxt"] = 0.0
    run_until(clock[0] + 10, d2)
    after = writes[n_writes:]
    print("ADOPT addbridge=%d setkstate=%d stp_state_writes=%d writes=%d forwarding=%d" % (
        mstp.addbridge - adds, setk[0] - n_setk, len(stp_writes) - n_stp, len(after),
        sum(1 for (t, k, s) in after if s == "4")))
    print("ADOPT-PORTWRITES %d" % sum(1 for (t, k, a) in port_writes if t >= mark))
    for (t, k, s) in after:
        if before.get(k) != s:
            print("CHANGED %s %s -> %s at +%.2f" % (k, before.get(k), s, t - mark))
elif scenario in ("swss", "swss-leave", "swss-leave-old"):
    # swss restarts: a new Bridge (stp_state 0), the chip rebuilt in the
    # boot's order, every link down and up again; mstpd runs without it.
    # swss-leave: the leave first (every port down, its marker), the far ends
    # stay there, the new syncd's APPL_DB brings the ports up at once, and
    # vlanmgrd's new Bridge comes 4 s after PortInitDone (as on the VS);
    # swss-leave-old: the same with a join taken there released by the rule
    # before the gate (the fault the lab found)
    leave = scenario != "swss"
    R = clock[0] + 1.0
    CHIP = ["101:5000"]
    l2d.syncd_id = lambda: CHIP[0]
    if leave:
        def the_leave():
            l2d.write_mark({"time": clock[0], "why": "stop", "syncd": CHIP[0],
                            "ports": [name(lb) for lb in labels if not lb.startswith("lag")]})
            for lb in labels:
                if not lb.startswith("lag"):
                    port_write(name(lb), [("admin_status", "down")])
        at(R - 0.6, the_leave)
    if scenario == "swss-leave-old":
        real_tick = d.join_tick
        def old_tick(force=False):
            if d.join is not None and d.stp_on and d.gate is None and not d.join.get("started"):
                d.join["started"] = clock[0]  # the fallback before the fix
            return real_tick(force)
        d.join_tick = old_tick
    def new_bridge():
        mstp.bridged = False
        mstp.gen += 1
        stp_state[0] = "0"
        write_stp_state()
    def restart():
        if leave:
            CHIP[0] = "202:7000"
            kept = set(far)
        reset_dbs(R)
        orch["queue"].clear()
        orch["inst"].clear()
        if not leave:
            new_bridge()
        for p in list(link):
            link.discard(p)
        for p in kernel:
            kernel[p] = 0 if p != "dummy" else 3
        kfwd.clear()
        complete_at.clear()
        glob_at[0] = None
        far.clear()
        train.clear()
        bpdu_at.clear()
        for p in list(carrier):
            if carrier[p] and carrier[p][-1][1]:
                carrier[p].append((clock[0], False))
        if leave:
            far.update(kept)  # the far ends are still cabled
            for lb in labels:
                if not lb.startswith("lag"):
                    carrier_check(name(lb))  # the new orchagent's ports up from CONFIG_DB
            loop["nxt"] = clock[0]  # PortInitDone's event: a full pass now
            at(R + 4.0, new_bridge)
    at(R, restart)
    boot_at(R, set())
    n_writes = len(writes)
    run_until(R + 100, d)
    freeze(mstp.took)
    writes[:] = writes[n_writes:]
    report(R, mstp.took)
    join_report(R, mstp.took)
print("SETKSTATE %d STPSTATE %s" % (setk[0], ",".join(stp_writes)))
for t, prio, msg in logs:
    if any(w in msg for w in ("spanning tree", "held", "passed to the chip", "BPDUs", "first forwarding", "Bridge was",
                              "join", "leave")):
        print("LOG %s%.2f %s" % ({l2d.syslog.LOG_ERR: "ERR ", l2d.syslog.LOG_WARNING: "WARNING "}.get(prio, ""), t, msg))
print("MARKER %s" % ("none" if l2d.read_join() is None else ",".join(l2d.read_join()["ports"])))
