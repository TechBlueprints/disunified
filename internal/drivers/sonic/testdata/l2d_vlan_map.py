# disunified-l2d and a VLAN in the switch's default STP instance
# (docs/drivers/sonic.md 11.44): how long the chip forwards a VLAN on a port
# that mstpd holds blocking, because the VLAN is not yet in its own instance.
#
# A model of orchagent and the chip over the DX010's captured STP tables
# (stp-vlan3001-20261115.json: Vlan4094 and Vlan3001 mapped, PortChannel1
# forwarding, every other port without link), with simulated time:
# - STP_PORT_STATE_TABLE SET makes the instance (StpOrch's addStpPort) and
#   the port's STP port; STP_VLAN_INSTANCE_TABLE SET maps the VLAN (made
#   if missing). A VLAN portsorch makes is in the default instance (no
#   SAI_VLAN_ATTR_STP_INSTANCE): it forwards on every member port.
# - In a VLAN's own instance a port forwards only with an STP port in state
#   FORWARDING; without one it blocks (the STG's zeroed entry).
# - The DX010's measured times: vlanmgrd -> portsorch 0.1 s, a member 0.05 s
#   after its CONFIG_DB row; at a boot the first link 4.73 s after l2d's
#   "spanning tree on" (the shortest of the 202511 boots, 2026-11-14/15).
# l2d's main loop is run as main() runs it: sync_stp every SYNC seconds,
# at once on a reload (SIGHUP), and every FAST seconds while l2d says a VLAN
# waits (l2d.fast; an l2d without it never does). At a boot the release gate
# (11.46) maps the VLANs at its first look, as stp_up did before it; this
# capture keeps no VLAN members or trap, so the gate never opens here and
# mstpd never starts: what is tested is the mapping (l2d_gate.py tests the
# gate).
#
# Every 10 ms each member port with link is checked: "open" while the chip
# forwards the VLAN on it and the kernel (mstpd) does not, "closed" while
# the chip blocks it and the kernel forwards (the fail-closed cost).
#
# Scenarios:
#   runtime-old  a VLAN made and, 0.25 s later, two members added (the
#                blocking cage, the forwarding uplink): the driver's order
#                before 11.44.
#   runtime-new  the same in the driver's 11.44 order: l2d nudged, the chip's
#                mapping waited for (polled every 0.1 s), then the members.
#   boot         a fresh l2d's stp_up over the chip as orchagent leaves it at
#                a boot (VLANs and members made, no STP instance, no link);
#                the uplink and the blocking cage link 4.73 s later.
#   late         as at the 2026-11-18 swss restart: StpOrch takes no state
#                for 15 s after l2d writes them; links come up at 3 s.
# With "-hold" (11.45: an image with the kit's sonic-swss 0006 and
# CONFIG_DB STP_EXTERNAL|GLOBAL hold=enabled) orchagent creates each VLAN in
# a holding instance with no STP port (no port forwards there), publishes
# it in STATE_DB, returns a VLAN whose mapping goes to it, and moves every
# held VLAN to the default instance when the row goes:
#   boot-hold, boot-nohold  a boot with the members made before l2d, as
#                orchagent makes them; prints "DEFAULT <vid> <port> <s>",
#                how long a member sat in the default instance, link or not.
#   absent-hold, absent-nohold  as at the 2026-12-03 first boot: l2d is not
#                there; the links come up at 4.73 s and the bridge installs
#                and starts l2d at 240 s.
#   stpoff-hold  a running switch, held, mapped; spanning tree turned off
#                with the row still there (the dead-man, --teardown): l2d
#                must take the row away before the VLANs go, or they stay
#                held. Prints "HELD <vid>" for each VLAN held at the end.
#
# Prints "MAPPED <vid> <seconds after the scenario's start>", "OPEN <vid>
# <port> <seconds>", "CLOSED <vid> <port> <seconds>", "WAIT <seconds>" (the
# driver's wait, runtime-new), then l2d's log lines about instances.
#
# usage: python3 l2d_vlan_map.py <l2d.py> <capture.json> <scenario> <tmpdir>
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
scenario, tmp = sys.argv[3], sys.argv[4]
if hasattr(l2d, "STP_RETIRED"):
    l2d.STP_RETIRED = os.path.join(tmp, "stp-retired")
    l2d.STP_REPAIR = os.path.join(tmp, "stp-repair")

T0 = 1000.0
clock = [T0]
events = []  # (time, seq, fn)


def at(t, fn):
    events.append((t, len(events), fn))
    events.sort()


def run_events():
    while events and events[0][0] <= clock[0] + 1e-9:
        _, _, fn = events.pop(0)
        fn()


def sleep(s):  # l2d's own waits: time passes, orchagent keeps working
    end = clock[0] + s
    while clock[0] < end - 1e-9:
        clock[0] = min(end, clock[0] + 0.01)
        run_events()
        sample(0.01)


l2d.time = types.SimpleNamespace(time=lambda: clock[0], sleep=sleep, strftime=lambda *a: "")
logs = []
l2d.log = lambda msg, prio=None: logs.append(msg)

cap = json.load(open(sys.argv[2]))
dbs = {n: cap[n] for n in ("CONFIG_DB", "APPL_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB")}
brif = [p for p in cap["kernel"]["brif"] if p != "dummy"] + ["dummy"]
kernel = {p: int(s) for p, s in cap["kernel"]["brport_state"].items()}
A = "ASIC_STATE:SAI_OBJECT_TYPE_"
UPLINK, CAGE = "PortChannel1", "Ethernet112"  # the forwarding uplink; an empty cage of the capture
link = {UPLINK}


def asic(kind):
    return {k.split(":", 2)[2]: h for k, h in dbs["ASIC_DB"].items() if k.startswith(A + kind + ":")}


def vlan_oid(vid):
    for oid, h in asic("VLAN").items():
        if h.get("SAI_VLAN_ATTR_VLAN_ID") == str(vid):
            return oid
    return None


inst = {}
for oid, h in asic("VLAN").items():
    if h.get("SAI_VLAN_ATTR_STP_INSTANCE"):
        inst[int(h["SAI_VLAN_ATTR_VLAN_ID"])] = h["SAI_VLAN_ATTR_STP_INSTANCE"]
used = set(inst.values()) | {h["SAI_STP_PORT_ATTR_STP"] for h in asic("STP_PORT").values()}
default = sorted(o for o in asic("STP") if o not in used)[0]
seq = [0x5000]


def new_oid(kind):
    seq[0] += 1
    return "oid:0x%x%08x" % ({"STP": 0x10, "STP_PORT": 0x2e, "VLAN": 0x26}[kind], seq[0])


def bridge_port(name):
    oid = None
    for m in ("COUNTERS_PORT_NAME_MAP", "COUNTERS_LAG_NAME_MAP"):
        oid = oid or dbs["COUNTERS_DB"].get(m, {}).get(name)
    for bp, h in asic("BRIDGE_PORT").items():
        if h.get("SAI_BRIDGE_PORT_ATTR_TYPE") == "SAI_BRIDGE_PORT_TYPE_PORT" and h.get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == oid:
            return bp
    return None


def stp_port(name, oid):
    bp = bridge_port(name)
    for k, h in asic("STP_PORT").items():
        if h.get("SAI_STP_PORT_ATTR_BRIDGE_PORT") == bp and h.get("SAI_STP_PORT_ATTR_STP") == oid:
            return k
    return None


hold = [None]  # the holding instance's oid while the hold is on
cfg_hold = [False]


def holding():
    return hold[0]


SAI = {0: "BLOCKING", 1: "BLOCKING", 2: "BLOCKING", 3: "LEARNING", 4: "FORWARDING"}
hold_states = [0.0]  # StpOrch takes no state before this time ("late")
queue = []


def take(table, op, key, fields):
    if table == "STP_PORT_STATE_TABLE":
        if clock[0] < hold_states[0]:
            return False
        name, vid = key.rsplit(":", 1)
        vid = int(vid)
        if op == "DEL":
            k = stp_port(name, inst.get(vid))
            if k:
                del dbs["ASIC_DB"][A + "STP_PORT:" + k]
            return True
        if vid not in inst:
            inst[vid] = new_oid("STP")
            dbs["ASIC_DB"][A + "STP:" + inst[vid]] = {}
        k = stp_port(name, inst[vid])
        if k is None:
            k = new_oid("STP_PORT")
            dbs["ASIC_DB"][A + "STP_PORT:" + k] = {"SAI_STP_PORT_ATTR_BRIDGE_PORT": bridge_port(name),
                                                  "SAI_STP_PORT_ATTR_STP": inst[vid]}
        dbs["ASIC_DB"][A + "STP_PORT:" + k]["SAI_STP_PORT_ATTR_STATE"] = "SAI_STP_PORT_STATE_" + SAI[int(fields["state"])]
        return True
    if table == "STP_VLAN_INSTANCE_TABLE":
        vid = int(key[4:])
        voi = vlan_oid(vid)
        if voi is None:
            return False
        if op == "SET":
            n = int(fields["stp_instance"])
            if n not in inst:
                inst[n] = new_oid("STP")
                dbs["ASIC_DB"][A + "STP:" + inst[n]] = {}
            dbs["ASIC_DB"][A + "VLAN:" + voi]["SAI_VLAN_ATTR_STP_INSTANCE"] = inst[n]
            dbs["APPL_DB"]["STP_VLAN_INSTANCE_TABLE:" + key] = dict(fields)
            if vid not in mapped_at:
                mapped_at[vid] = clock[0] - start[0]
        else:
            # removeVlanFromStpInstance: to the holding instance while the
            # hold is on, else the default; then the instance and its ports
            h = dbs["ASIC_DB"][A + "VLAN:" + voi]
            if holding():
                h["SAI_VLAN_ATTR_STP_INSTANCE"] = holding()
            else:
                h.pop("SAI_VLAN_ATTR_STP_INSTANCE", None)
            o = inst.pop(vid, None)
            if o:
                for k in [k for k, v in dbs["ASIC_DB"].items()
                          if k.startswith(A + "STP_PORT:") and v.get("SAI_STP_PORT_ATTR_STP") == o]:
                    del dbs["ASIC_DB"][k]
                dbs["ASIC_DB"].pop(A + "STP:" + o, None)
        return True
    return True


def orch():
    todo = list(queue)
    del queue[:]
    for t in todo:  # StpOrch's tables in name order: port states, then VLANs
        if t[0] == "STP_PORT_STATE_TABLE" and not take(*t):
            queue.append(t)
    for t in todo:
        if t[0] != "STP_PORT_STATE_TABLE" and not take(*t):
            queue.append(t)


class Producer(object):
    def __init__(self, table):
        self.table = table

    def set(self, key, fvs):
        if self.table == "STP_PORT_STATE_TABLE":
            dbs["APPL_DB"]["%s:%s" % (self.table, key)] = dict(fvs)
        queue.append((self.table, "SET", key, dict(fvs)))
        orch()

    def _del(self, key):
        dbs["APPL_DB"].pop("%s:%s" % (self.table, key), None)
        queue.append((self.table, "DEL", key, {}))
        orch()


class Raw(object):
    def __init__(self, table):
        self.table = table

    def _del(self, key):
        dbs["APPL_DB"].pop("%s:%s" % (self.table, key), None)


class HoldRow(object):
    """CONFIG_DB STP_EXTERNAL: a DEL makes orchagent release every held VLAN
    to the default instance and drop the holding instance (0006's stopHold),
    10 ms later."""
    def _del(self, key):
        dbs["CONFIG_DB"].pop("STP_EXTERNAL|" + key, None)
        cfg_hold[0] = False

        def release():
            for h in asic("VLAN").values():
                if holding() and h.get("SAI_VLAN_ATTR_STP_INSTANCE") == holding():
                    h.pop("SAI_VLAN_ATTR_STP_INSTANCE", None)
            dbs["ASIC_DB"].pop(A + "STP:" + str(holding()), None)
            hold[0] = None
            dbs["STATE_DB"].get("STP_TABLE|GLOBAL", {}).pop("hold_instance", None)
        at(clock[0] + 0.01, release)


def hold_on():
    hold[0] = new_oid("STP")
    dbs["ASIC_DB"][A + "STP:" + hold[0]] = {}
    dbs["STATE_DB"].setdefault("STP_TABLE|GLOBAL", {})["hold_instance"] = hold[0]
    dbs["CONFIG_DB"]["STP_EXTERNAL|GLOBAL"] = {"hold": "enabled"}
    cfg_hold[0] = True


l2d.put = lambda table, key, pairs: table.set(key, pairs)
def fake_run(args, *a, **k):
    """`bridge link set dev <p> state <n>` (stp_down) sets the kernel's state."""
    if args[:3] == ["/usr/sbin/bridge", "link", "set"] and "state" in args:
        kernel[args[args.index("dev") + 1]] = int(args[args.index("state") + 1])
    return types.SimpleNamespace(stdout="", stderr="", returncode=0)


l2d.run = fake_run
l2d.bridge_ports = lambda: sorted(brif)
# the release gate (11.46) sets a port's kernel state over netlink and reads
# its link from sysfs
l2d.set_kstate = lambda p, s: kernel.__setitem__(p, s) if kernel.get(p) else None
l2d.linked = lambda p: p in link
l2d.in_bridge = lambda p: p in brif
l2d.kstate = lambda p: kernel.get(p) if p in brif else None

# The chip's VLAN members (the capture keeps no VLAN_MEMBER rows): those
# a scenario adds.
members = {}

open_t, closed_t, default_t = {}, {}, {}


def chip_forwards(vid, port):
    voi = vlan_oid(vid)
    st = dbs["ASIC_DB"][A + "VLAN:" + voi].get("SAI_VLAN_ATTR_STP_INSTANCE")
    if not st or st == default:
        return True
    if st == holding():
        return False  # no STP port in the holding instance: Disable
    k = stp_port(port, st)
    return bool(k) and dbs["ASIC_DB"][A + "STP_PORT:" + k].get("SAI_STP_PORT_ATTR_STATE") == "SAI_STP_PORT_STATE_FORWARDING"


def sample(dt):
    for vid, ps in members.items():
        if vlan_oid(vid) is None:
            continue
        st = dbs["ASIC_DB"][A + "VLAN:" + vlan_oid(vid)].get("SAI_VLAN_ATTR_STP_INSTANCE")
        for p in ps:
            if not st or st == default:
                default_t[(vid, p)] = default_t.get((vid, p), 0.0) + dt
        for p in ps:
            if p not in link:
                continue
            chip, kern = chip_forwards(vid, p), kernel.get(p) == 3
            if chip and not kern:
                open_t[(vid, p)] = open_t.get((vid, p), 0.0) + dt
            elif kern and not chip:
                closed_t[(vid, p)] = closed_t.get((vid, p), 0.0) + dt


def set_kernel(port, state):
    """mstpd sets a port's kernel state; rtnetlink tells l2d at once."""
    kernel[port] = state
    if d.stp_on:
        d.on_link(l2d.RTM_NEWLINK, port, None, state)


def make_vlan(vid):
    """`config vlan add`: CONFIG_DB now, the chip's VLAN (default instance)
    0.1 s later, as vlanmgrd and portsorch do."""
    dbs["CONFIG_DB"]["VLAN|Vlan%d" % vid] = {"vlanid": str(vid)}
    def made():
        h = {"SAI_VLAN_ATTR_VLAN_ID": str(vid)}
        if holding():
            h["SAI_VLAN_ATTR_STP_INSTANCE"] = holding()
        dbs["ASIC_DB"][A + "VLAN:" + new_oid("VLAN")] = h
    at(clock[0] + 0.1, made)
    orch()


def add_member(vid, port):
    dbs["CONFIG_DB"]["VLAN_MEMBER|Vlan%d|%s" % (vid, port)] = {"tagging_mode": "tagged"}
    at(clock[0] + 0.05, lambda: members.setdefault(vid, set()).add(port))


d = l2d.L2d()
db = d.db
db.appl, db.cfg, db.state, db.asic, db.counters = "APPL_DB", "CONFIG_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB"
db.keys = lambda conn, pattern: sorted(k for k in dbs[conn] if fnmatch.fnmatchcase(k, pattern))
db.hgetall = lambda conn, key: dict(dbs[conn].get(key, {}))
db.port_pst, db.vlan_pst, db.flush_pst = Producer("STP_PORT_STATE_TABLE"), Producer("STP_VLAN_INSTANCE_TABLE"), \
    Producer("STP_FASTAGEING_FLUSH_TABLE")
db.vlan_tbl_pst = Producer("VLAN_TABLE")
db.port_raw, db.vlan_raw, db.flush_raw = Raw("STP_PORT_STATE_TABLE"), Raw("STP_VLAN_INSTANCE_TABLE"), \
    Raw("STP_FASTAGEING_FLUSH_TABLE")
db.st_port = Raw("DUI_STP_PORT_TABLE")
db.st_bridge = Producer("DUI_STP_TABLE")
db.hold_cfg = HoldRow()
db.copp, db.copp_group = Producer("COPP_TRAP"), Producer("COPP_GROUP")
mapped_at = {}
start = [T0]

nxt, fast_nxt = [0.0], [0.0]


def l2d_pass(reload=False):
    """One turn of l2d's main loop (its sync's spanning-tree part)."""
    now = clock[0]
    gating = getattr(d, "gate", None) is not None and not d.stp_on  # the release gate's wait (11.46)
    if now >= nxt[0] or reload:
        if gating:
            d.stp_on = d.stp_up()
        else:
            d.sync_stp()
        nxt[0] = clock[0] + l2d.SYNC
        fast_nxt[0] = clock[0] + getattr(l2d, "FAST", l2d.SYNC)
    elif (gating or getattr(d, "fast", False)) and now >= fast_nxt[0]:
        if gating:
            d.stp_on = d.stp_up()
        else:
            d.sync_stp()
        fast_nxt[0] = clock[0] + l2d.FAST


def run_until(t):
    while clock[0] < t - 1e-9:
        l2d_pass()
        run_events()
        clock[0] += 0.01
        run_events()
        if queue:
            orch()  # orchagent retries what it could not take
        sample(0.01)


def own(vid):
    voi = vlan_oid(vid)
    st = voi and dbs["ASIC_DB"][A + "VLAN:" + voi].get("SAI_VLAN_ATTR_STP_INSTANCE")
    return bool(st) and st != default


if scenario in ("runtime-old", "runtime-new"):
    # A running switch: l2d adopted it long ago (its first passes have
    # mapped what the capture has). The VLAN is made just after one of its
    # passes, the worst phase: the next is SYNC seconds away.
    d.stp_on = True
    d.settle = 0.0
    run_until(T0 + 10.01)
    link.add(CAGE)  # the cage linked; mstpd holds it blocking
    set_kernel(CAGE, 4)
    run_until(nxt[0] + 0.02)
    start[0] = clock[0]
    make_vlan(3002)
    run_until(clock[0] + 0.25)
    if scenario == "runtime-new":
        t = clock[0]
        l2d_pass(reload=True)  # the batch's nudge: l2d's SIGHUP reload
        while not own(3002) and clock[0] < t + 20:
            run_until(clock[0] + 0.1)
        print("WAIT %.2f" % (clock[0] - t))
    add_member(3002, CAGE)
    add_member(3002, UPLINK)
    run_until(clock[0] + 6)
elif scenario in ("boot", "late", "boot-hold", "boot-nohold", "absent-hold", "absent-nohold", "stpoff-hold"):
    # The chip as orchagent leaves it at a boot or a swss restart: the VLANs
    # and their members made, no STP instance, no STP port, no link; a fresh
    # mstpd holds every port discarding.
    for k in [k for k in dbs["ASIC_DB"] if k.startswith((A + "STP_PORT:", A + "STP:"))]:
        if not k.endswith(default):
            del dbs["ASIC_DB"][k]
    if scenario.endswith("-hold"):
        hold_on()
    for h in asic("VLAN").values():
        h.pop("SAI_VLAN_ATTR_STP_INSTANCE", None)
        if holding():
            h["SAI_VLAN_ATTR_STP_INSTANCE"] = holding()  # born held
    for k in [k for k in dbs["APPL_DB"] if k.startswith("STP_")]:
        del dbs["APPL_DB"][k]
    inst.clear()
    link.clear()
    for p in kernel:
        kernel[p] = 0 if p != "dummy" else 3
    kernel[UPLINK] = 4
    sysd = os.path.join(tmp, "sys")
    os.makedirs(os.path.join(sysd, "Bridge", "bridge"))
    open(os.path.join(sysd, "Bridge", "bridge", "stp_state"), "w").write("0\n")
    open(os.path.join(sysd, "Bridge", "ifindex"), "w").write("4\n")
    hook = os.path.join(tmp, "bridge-stp")
    open(hook, "w").write("#!/bin/sh\nexit 0\n")
    os.chmod(hook, 0o755)
    l2d.SYS, l2d.HOOK = sysd, hook
    real_wr = l2d.wr
    l2d.wr = lambda path, value: real_wr(path, "2" if path.endswith("stp_state") and value == "1" else value)
    d.mstp = types.SimpleNamespace(start=lambda: True, has_bridge=lambda: True, bridge=lambda: {}, ports=lambda: [],
                                   ctl=lambda *a: True, running=lambda: True, stop=lambda: None,
                                   json=lambda *a: None)
    if scenario == "late":
        hold_states[0] = clock[0] + 15
    start[0] = clock[0]
    if scenario in ("boot-hold", "boot-nohold", "absent-hold", "absent-nohold", "stpoff-hold"):
        # members exist before l2d runs, as orchagent makes them at a boot
        members.setdefault(4094, set()).update({UPLINK, CAGE})
    absent = scenario.startswith("absent")
    if not absent:
        d.stp_on = d.stp_up()
        print("STP_ON %s" % d.stp_on)
    nxt[0] = 0.0 if not absent else 1e18
    up = 4.73 if scenario != "late" else 3.0

    def linked():
        # The uplink is the root port: forwarding at the root's first BPDU.
        # The cage is a redundant link mstpd blocks. Before mstpd runs (the
        # release gate, 11.46) a port links blocking in user-space mode.
        link.update({UPLINK, CAGE})
        set_kernel(UPLINK, 3 if d.stp_on else 4)
        set_kernel(CAGE, 4)
        members.setdefault(4094, set()).update({UPLINK, CAGE})
    at(T0 + up, linked)
    if absent:
        def installed():  # the bridge's first apply installs l2d and starts it
            d.stp_on = d.stp_up()
            nxt[0] = 0.0
        at(T0 + 240, installed)
        run_until(T0 + 260)
    else:
        run_until(T0 + 20)
    if scenario == "stpoff-hold":
        d.stp_down("teardown")
        nxt[0] = 1e18  # spanning tree off: no more passes map anything
        run_until(clock[0] + 2)
        for vid in sorted(int(h["SAI_VLAN_ATTR_VLAN_ID"]) for h in asic("VLAN").values()
                          if "SAI_VLAN_ATTR_VLAN_ID" in h and holding() and
                          h.get("SAI_VLAN_ATTR_STP_INSTANCE") == holding()):
            print("HELD %d" % vid)
        if cfg_hold[0]:
            print("HOLDROW")

for vid in sorted(mapped_at):
    print("MAPPED %d %.2f" % (vid, mapped_at[vid]))
for (vid, p), t in sorted(open_t.items()):
    if t > 0.005:
        print("OPEN %d %s %.2f" % (vid, p, t))
for (vid, p), t in sorted(closed_t.items()):
    if t > 0.005:
        print("CLOSED %d %s %.2f" % (vid, p, t))
for (vid, p), t in sorted(default_t.items()):
    if t > 0.005:
        print("DEFAULT %d %s %.2f" % (vid, p, t))
for msg in logs:
    if "instance" in msg.lower():
        print("LOG " + msg)
