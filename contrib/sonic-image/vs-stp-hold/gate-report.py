#!/usr/bin/env python3
"""gate-report.py <run dir> [--ports Ethernet8,PortChannel1 --legs nbra,bond1]

Reduces one gate-rig.sh run (docs/drivers/sonic.md 11.46) to the times that
answer it, in seconds after the switch create (the recording's clock; the
journal, collected with --utc, is shifted by the whole hours between them):

- when ASIC_DB held what each test port needs (its bridge port, its VLAN
  members, an aggregate's members enabled; the VLANs in their own instance,
  the STP trap), from orchagent's recording;
- when mstpd took Bridge, from the journal;
- each test port's first learning or forwarding in the chip (STP port
  states in the recording) and in the kernel (the bridge's own lines);
- the first BPDU from the switch on each of the neighbour's legs (the
  pcaps), and whether the chip model (watch.log) was dropping them then;
- each instant at which both of the switch's test ports and both of the
  neighbour's legs forwarded in the kernel (a loop), and the end states.

Reads: sairedis.rec, journal.txt, watch.log, bpdu-<leg>.pcap. Read-only.
"""
import datetime
import os
import re
import struct
import sys

run = sys.argv[1]
ports = ["Ethernet8", "PortChannel1"]
legs = ["nbra", "bond1"]
for i, a in enumerate(sys.argv):
    if a == "--ports":
        ports = sys.argv[i + 1].split(",")
    if a == "--legs":
        legs = sys.argv[i + 1].split(",")


def f(name):
    return os.path.join(run, name)


# --- the recording ---------------------------------------------------------
boot = []
for ln in open(f("sairedis.rec"), errors="replace"):
    p = ln.rstrip("\n").split("|")
    if len(p) >= 3 and p[1] == "c" and p[2].startswith("SAI_OBJECT_TYPE_SWITCH:"):
        boot = []
    boot.append(p)
t0 = datetime.datetime.strptime(boot[0][0], "%Y-%m-%d.%H:%M:%S.%f")
day = t0.date()


def rt(ts):
    return (datetime.datetime.strptime(ts, "%Y-%m-%d.%H:%M:%S.%f") - t0).total_seconds()


name_of, lag_name = {}, {}
objs = {}  # oid -> (class, attrs)
hist = []  # (t, op, cls, oid, attrs)
for p in boot:
    if len(p) < 3 or p[1] not in ("c", "s", "r"):
        continue
    typ, _, oid = p[2].partition(":")
    cls = typ.replace("SAI_OBJECT_TYPE_", "")
    a = dict(x.split("=", 1) for x in p[3:] if "=" in x)
    t = rt(p[0])
    if cls == "HOSTIF" and p[1] == "c" and "SAI_HOSTIF_ATTR_NAME" in a:
        name_of[a.get("SAI_HOSTIF_ATTR_OBJ_ID")] = a["SAI_HOSTIF_ATTR_NAME"]
    hist.append((t, p[1], cls, oid, a))
# a LAG's name: its member's (CONFIG_DB is not in the recording)
lags = {}
for t, op, cls, oid, a in hist:
    if cls == "LAG_MEMBER" and op == "c":
        lags.setdefault(a["SAI_LAG_MEMBER_ATTR_LAG_ID"], []).append(oid)


def chip_at(t_end):
    """The objects as they were at t_end."""
    o = {}
    for t, op, cls, oid, a in hist:
        if t > t_end:
            break
        if op == "c":
            o[oid] = (cls, dict(a))
        elif op == "s" and oid in o:
            o[oid][1].update(a)
        elif op == "r":
            o.pop(oid, None)
    return o


# when each test port was complete: walk every change and test
lag_oid = next(iter(lags), None)
port_oid = {}
for oid, n in name_of.items():
    port_oid[n] = oid
if lag_oid:
    port_oid["PortChannel1"] = lag_oid


def complete(o, port):
    pid = port_oid.get(port)
    bp = next((k for k, (c, a) in o.items() if c == "BRIDGE_PORT" and a.get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == pid), None)
    if not bp:
        return False
    if not any(c == "VLAN_MEMBER" and a.get("SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID") == bp for c, a in o.values()):
        return False
    if port.startswith("PortChannel"):
        ms = [a for c, a in o.values() if c == "LAG_MEMBER" and a.get("SAI_LAG_MEMBER_ATTR_LAG_ID") == pid]
        if not ms or any(a.get("SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE") == "true" or
                         a.get("SAI_LAG_MEMBER_ATTR_EGRESS_DISABLE") == "true" for a in ms):
            return False
    return True


def glob(o):
    if not any(c == "HOSTIF_TRAP" and a.get("SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE") == "SAI_HOSTIF_TRAP_TYPE_STP" for c, a in o.values()):
        return False
    for c, a in o.values():
        if c == "VLAN" and a.get("SAI_VLAN_ATTR_VLAN_ID") == "4094":
            # in an instance with STP ports: its own (the holding one has none)
            inst = a.get("SAI_VLAN_ATTR_STP_INSTANCE")
            return bool(inst) and any(cc == "STP_PORT" and aa.get("SAI_STP_PORT_ATTR_STP") == inst for cc, aa in o.values())
    return False


changes = sorted({t for t, op, cls, *_ in hist if cls in ("BRIDGE_PORT", "VLAN_MEMBER", "LAG_MEMBER", "VLAN", "STP_PORT", "HOSTIF_TRAP")})
since = {p: None for p in ports}
gsince = None
o = {}
idx = 0
for t in changes:
    while idx < len(hist) and hist[idx][0] <= t:
        _, op, cls, oid, a = hist[idx]
        if op == "c":
            o[oid] = (cls, dict(a))
        elif op == "s" and oid in o:
            o[oid][1].update(a)
        elif op == "r":
            o.pop(oid, None)
        idx += 1
    for p in ports:
        ok = complete(o, p)
        since[p] = (since[p] if since[p] is not None else t) if ok else None
    g = glob(o)
    gsince = (gsince if gsince is not None else t) if g else None

# each test port's STP port states in the chip (Vlan4094's instance)
stp_open = {}
bp_of = {}
for t, op, cls, oid, a in hist:
    if cls == "BRIDGE_PORT" and op == "c":
        for p in ports:
            if a.get("SAI_BRIDGE_PORT_ATTR_PORT_ID") == port_oid.get(p):
                bp_of[oid] = p
stp_port_of = {}
for t, op, cls, oid, a in hist:
    if cls == "STP_PORT" and op == "c" and a.get("SAI_STP_PORT_ATTR_BRIDGE_PORT") in bp_of:
        stp_port_of[oid] = bp_of[a["SAI_STP_PORT_ATTR_BRIDGE_PORT"]]
    if cls == "STP_PORT" and oid in stp_port_of:
        st = a.get("SAI_STP_PORT_ATTR_STATE", "")
        if st.endswith(("LEARNING", "FORWARDING")):
            stp_open.setdefault(stp_port_of[oid], t)

# --- the journal -------------------------------------------------------------
jt = re.compile(r"^\w{3} \d\d (\d\d:\d\d:\d\d\.\d+) \S+ (\S+?)(?:\[\d+\])?: (.*)$")


# The recording may be in local time and the journal (collected --utc) in
# UTC: the hours between them, from swss's start in the journal, which the
# switch create follows within a minute or two.
shift = 0.0
for ln in open(f("journal.txt"), errors="replace"):
    m = jt.match(ln.rstrip("\n"))
    if m and m.group(2) == "systemd" and "Started swss.service" in m.group(3):
        swss = datetime.datetime.combine(day, datetime.datetime.strptime(m.group(1), "%H:%M:%S.%f").time())
        shift = round((swss - t0).total_seconds() / 3600.0) * 3600.0
        break


def jtime(clock):
    return (datetime.datetime.combine(day, datetime.datetime.strptime(clock, "%H:%M:%S.%f").time()) - t0).total_seconds() - shift


kstate = {}  # port -> [(t, state)]
addbridge = None
l2d = []
for ln in open(f("journal.txt"), errors="replace"):
    m = jt.match(ln.rstrip("\n"))
    if not m:
        continue
    clock, who, text = m.groups()
    t = jtime(clock)
    if t < -60:
        continue
    g = re.match(r"(Bridge|nbr0): port \d+\((\S+)\) entered (\w+) state", text)
    if who == "kernel" and g:
        kstate.setdefault(g.group(2), []).append((t, g.group(3)))
    if who == "mstpd" and "create_br: Add bridge Bridge" in text and addbridge is None:
        addbridge = t
    if who == "disunified-l2d" and re.search(r"spanning tree|held|passed to the chip|BPDUs|first forwarding|Vlan4094 in", text):
        l2d.append((t, text))

# --- watch.log and the pcaps ----------------------------------------------
drops = []  # (t, dropping)
watch = []
if os.path.exists(f("watch.log")):
    for ln in open(f("watch.log")):
        clock, _, text = ln.rstrip("\n").partition(" ")
        try:
            t = jtime(clock)
        except ValueError:
            continue
        watch.append((t, text))
        if text.startswith("chip model: BPDUs"):
            drops.append((t, "dropped" in text))


def dropping_at(t):
    d = False
    for tt, v in drops:
        if tt <= t:
            d = v
    return d


def pcap(path):
    out = []
    if not os.path.exists(path):
        return out
    b = open(path, "rb").read()
    if len(b) < 24:
        return out
    magic = struct.unpack("<I", b[:4])[0]
    nano = magic == 0xa1b23c4d
    off = 24
    while off + 16 <= len(b):
        sec, frac, incl, _ = struct.unpack("<IIII", b[off:off + 16])
        data = b[off + 16:off + 16 + incl]
        off += 16 + incl
        ts = datetime.datetime.utcfromtimestamp(sec + frac / (1e9 if nano else 1e6))
        out.append(((ts - t0).total_seconds() - shift, data[6:12].hex(":")))
    return out


own = {}
for leg in legs:
    own[leg] = None
first_bpdu = {}
for leg in legs:
    frames = pcap(f("bpdu-%s.pcap" % leg))
    srcs = sorted({s for _, s in frames})
    # the neighbour's own frames: the source seen first on the leg before
    # the switch spoke, or the one that is not the switch's (the switch
    # sends from its system MAC on every port)
    counts = {s: sum(1 for _, x in frames if x == s) for s in srcs}
    first_bpdu[leg] = [(t, s) for t, s in frames]
sw_mac = None
common = set.intersection(*[{s for _, s in first_bpdu[l]} for l in legs]) if all(first_bpdu.values()) else set()
if len(common) == 1:
    sw_mac = common.pop()


# --- the report ------------------------------------------------------------
def fmt(t):
    return "%.2f" % t if t is not None else "-"


print("run %s (seconds after the switch create at %s, the recording's clock)" % (os.path.basename(run.rstrip("/")), t0.strftime("%H:%M:%S.%f")[:-3]))
for t, text in watch:
    if "orchagent" in text or "chip model" in text:
        print("  %7.2f  watch: %s" % (t, text))
print("chip complete: %s" % ", ".join("%s %s" % (p, fmt(since[p])) for p in ports) +
      "; Vlan4094 mapped with STP ports and the trap %s" % fmt(gsince))
req = max([x for x in list(since.values()) + [gsince] if x is not None] or [0])
print("mstpd took Bridge: %s (%s the chip was complete)" % (
    fmt(addbridge), "%.2f s after" % (addbridge - req) if addbridge is not None and addbridge >= req else
    "%.2f s BEFORE" % (req - addbridge) if addbridge is not None else "?"))
for leg in legs:
    sent = [t for t, s in first_bpdu[leg] if s == sw_mac] if sw_mac else []
    t = sent[0] if sent else None
    print("first switch BPDU on %s: %s%s" % (leg, fmt(t), " (the chip model dropping)" if t is not None and dropping_at(t) else ""))
for p in ports:
    kf = next((t for t, s in kstate.get(p, []) if s in ("learning", "forwarding") and (addbridge is None or t >= addbridge)), None)
    co = stp_open.get(p)
    print("%s: kernel learning/forwarding %s, chip %s; chip objects complete %s (chip open %s after complete)" % (
        p, fmt(kf), fmt(co), fmt(since[p]), "%.2f s" % (co - since[p]) if co is not None and since[p] is not None else "-"))


def state_at(port, t):
    s = "disabled"
    for tt, v in kstate.get(port, []):
        if tt <= t:
            s = v
    return s


instants = sorted({t for p in ports + legs for t, _ in kstate.get(p, [])})
loop, start = [], None
for t in instants:
    allf = all(state_at(p, t) == "forwarding" for p in ports + legs)
    if allf and start is None:
        start = t
    if not allf and start is not None:
        loop.append((start, t))
        start = None
if start is not None:
    loop.append((start, None))
print("all four forwarding in the kernel (a loop): %s" % (
    "; ".join("%s-%s" % (fmt(a), fmt(b)) for a, b in loop) if loop else "never"))
print("end: " + ", ".join("%s %s" % (p, state_at(p, 1e9)) for p in ports + legs))
for t, text in l2d:
    print("  %7.2f  l2d: %s" % (t, text[:220]))
