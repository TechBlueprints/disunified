#!/usr/bin/env python3
"""stp-boot-objects.py <sairedis.rec[.gz]>... journal=<journal.txt[.gz]> [utc_offset=<hours>] > out.json

Reduces a switch's boot to the order in which the chip got what spanning tree
needs (docs/drivers/sonic.md 11.46): from orchagent's SAI recording, for the
last boot in it (the last switch create), every create, set and remove of a
bridge port, VLAN, VLAN member, LAG, LAG member, STP instance and STP port,
the STP trap's create, and each port's host-interface oper status (the
kernel's link); from the boot's journal (`journalctl -o short-precise`, the
same clock), each aggregate's kernel link-up and each bridge port's mstpd
transitions, and l2d's own start and mapping lines.

Kept: object classes, oids, the attributes that join them, and times in
seconds after the switch create. Dropped: MAC addresses (no fdb_event line
is read), host names, every other attribute. Port and aggregate names are
replaced by labels (p01..., lag1...) in order of first appearance, so the
output says how the chip filled, not what is cabled where.

`utc_offset` is the journal's local time minus the recording's (hours, the
journal of a switch in MST against a recording in UTC: -7). Read-only.
"""
import collections
import datetime
import gzip
import json
import re
import sys

args = [a for a in sys.argv[1:] if "=" not in a]
opts = dict(a.split("=", 1) for a in sys.argv[1:] if "=" in a)
offset = float(opts.get("utc_offset", "0"))


def lines(path):
    op = gzip.open if path.endswith(".gz") else open
    with op(path, "rt", errors="replace") as fh:
        for ln in fh:
            yield ln.rstrip("\n")


def rec_time(ts):
    return datetime.datetime.strptime(ts, "%Y-%m-%d.%H:%M:%S.%f")


# --- the recording: the last boot ----------------------------------------
boot = []
for f in args:
    for ln in lines(f):
        p = ln.split("|")
        if len(p) < 3:
            continue
        if p[1] == "c" and p[2].startswith("SAI_OBJECT_TYPE_SWITCH:"):
            boot = [p]
        elif boot:
            boot.append(p)
if not boot:
    sys.exit("no switch create in the recording")
t0 = rec_time(boot[0][0])

KEEP = {"BRIDGE_PORT", "VLAN", "VLAN_MEMBER", "LAG", "LAG_MEMBER", "STP", "STP_PORT"}
ATTRS = {
    "BRIDGE_PORT": ("SAI_BRIDGE_PORT_ATTR_TYPE", "SAI_BRIDGE_PORT_ATTR_PORT_ID"),
    "VLAN": ("SAI_VLAN_ATTR_VLAN_ID", "SAI_VLAN_ATTR_STP_INSTANCE"),
    "VLAN_MEMBER": ("SAI_VLAN_MEMBER_ATTR_VLAN_ID", "SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID"),
    "LAG": (),
    "LAG_MEMBER": ("SAI_LAG_MEMBER_ATTR_LAG_ID", "SAI_LAG_MEMBER_ATTR_PORT_ID",
                   "SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE", "SAI_LAG_MEMBER_ATTR_EGRESS_DISABLE"),
    "STP": (),
    "STP_PORT": ("SAI_STP_PORT_ATTR_STP", "SAI_STP_PORT_ATTR_BRIDGE_PORT", "SAI_STP_PORT_ATTR_STATE"),
}

name_of = {}  # port oid -> interface name (from its host interface)
hostif = {}  # host interface oid -> port oid
default_stp = ""
raw = []  # (t, op, class, oid, attrs) with real port oids
links = []  # (t, port oid, up)
for p in boot:
    t = round((rec_time(p[0]) - t0).total_seconds(), 6)
    op = p[1]
    if op == "G":
        for a in p[3:]:
            if a.startswith("SAI_SWITCH_ATTR_DEFAULT_STP_INST_ID="):
                default_stp = a.split("=", 1)[1]
        continue
    if op not in ("c", "s", "r"):
        continue
    typ, _, oid = p[2].partition(":")
    cls = typ.replace("SAI_OBJECT_TYPE_", "")
    attrs = dict(a.split("=", 1) for a in p[3:] if "=" in a)
    if cls == "HOSTIF":
        if op == "c" and attrs.get("SAI_HOSTIF_ATTR_TYPE") == "SAI_HOSTIF_TYPE_NETDEV":
            port = attrs.get("SAI_HOSTIF_ATTR_OBJ_ID", "")
            hostif[oid] = port
            name_of[port] = attrs.get("SAI_HOSTIF_ATTR_NAME", "")
        if "SAI_HOSTIF_ATTR_OPER_STATUS" in attrs and oid in hostif and op == "s":
            links.append((t, hostif[oid], attrs["SAI_HOSTIF_ATTR_OPER_STATUS"] == "true"))
        continue
    if cls == "HOSTIF_TRAP":
        if op == "c" and attrs.get("SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE") == "SAI_HOSTIF_TRAP_TYPE_STP":
            raw.append((t, "c", "HOSTIF_TRAP", oid, {"SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE": "SAI_HOSTIF_TRAP_TYPE_STP"}))
        continue
    if cls not in KEEP:
        continue
    raw.append((t, op, cls, oid, {k: v for k, v in attrs.items() if k in ATTRS[cls]}))

# --- labels: ports in order of first appearance as a bridge port, LAG member
# or link, aggregates in order of creation --------------------------------
label = {}
lags = [oid for (_, op, cls, oid, _) in raw if cls == "LAG" and op == "c"]
for i, oid in enumerate(lags):
    label[oid] = "lag%d" % (i + 1)
n = 0
for (_, op, cls, oid, a) in raw:
    for k in ("SAI_BRIDGE_PORT_ATTR_PORT_ID", "SAI_LAG_MEMBER_ATTR_PORT_ID"):
        port = a.get(k)
        if port and port not in label:
            n += 1
            label[port] = "p%02d" % n
for (_, port, _) in links:
    if port not in label:
        n += 1
        label[port] = "p%02d" % n


def relabel(a):
    return {k: label.get(v, v) for k, v in a.items()}


events = [[t, op, cls, label.get(oid, oid), relabel(a)] for (t, op, cls, oid, a) in raw]
kernel = collections.defaultdict(list)
for (t, port, up) in links:
    kernel[label[port]].append([t, "up" if up else "down"])
by_name = {name_of[o]: label[o] for o in label if o in name_of}

# --- the journal: aggregates' links, mstpd's transitions, l2d's lines ------
jt = re.compile(r"^\w{3} \d\d (\d\d:\d\d:\d\d\.\d+) \S+ (\S+?)(?:\[\d+\])?: (.*)$")
day = t0.strftime("%Y-%m-%d")
mstpd = collections.defaultdict(list)
l2d = []
lag_member = {}  # aggregate name -> member names (the kernel's "Port device X added")
if "journal" in opts:
    for ln in lines(opts["journal"]):
        m = jt.match(ln)
        if not m:
            continue
        clock, who, text = m.groups()
        t = (datetime.datetime.strptime(day + " " + clock, "%Y-%m-%d %H:%M:%S.%f") -
             datetime.timedelta(hours=offset) - t0).total_seconds()
        if t < 0:
            continue
        t = round(t, 6)
        g = re.match(r"(\S+): Port device (\S+) added", text)
        if who == "kernel" and g:
            lag_member.setdefault(g.group(1), []).append(g.group(2))
            continue
        g = re.match(r"set_if_up: Port (\S+) : (up|down)$", text)
        if who == "mstpd" and g:
            mstpd[g.group(1)].append([t, g.group(2)])
            continue
        g = re.match(r"MSTP_OUT_set_state: Bridge:(\S+):0 entering (\w+) state", text)
        if who == "mstpd" and g:
            mstpd[g.group(1)].append([t, g.group(2)])
            continue
        if who == "disunified-l2d":
            if text == "started" or text.startswith("spanning tree on"):
                l2d.append([t, text.split(":")[0]])
            elif re.match(r"Vlan\d+ in STP instance", text):
                l2d.append([t, "mapping asked"])
            elif re.match(r"(Ethernet|PortChannel)\S*: \w+ -> \w+$", text):
                port, change = text.split(": ", 1)
                l2d.append([t, "state", port, change])
# an aggregate's name -> label, by its members' labels
lag_label = {}
for (_, op, cls, oid, a) in raw:
    if cls == "LAG_MEMBER" and op == "c":
        member = next((nm for nm, lb in by_name.items() if lb == label.get(a.get("SAI_LAG_MEMBER_ATTR_PORT_ID"))), "")
        for lag, ms in lag_member.items():
            if member in ms:
                lag_label[lag] = label.get(a.get("SAI_LAG_MEMBER_ATTR_LAG_ID"), "")
by_name.update(lag_label)
for lag, lb in lag_label.items():
    ups = [e for e in mstpd.get(lag, []) if e[1] in ("up", "down")]
    if ups:
        # the aggregate's kernel link: its first up or down mstpd saw
        seen, out = None, []
        for t, s in ups:
            if s != seen:
                out.append([t, s])
                seen = s
        kernel[lb] = out
l2d = [e if len(e) == 2 else [e[0], "state %s %s" % (by_name.get(e[2], "?"), e[3])] for e in l2d]
mstpd_out = {}
for name, evs in mstpd.items():
    if name in by_name:
        st = [e for e in evs if e[1] not in ("up", "down")]
        mstpd_out[by_name[name]] = st

json.dump({
    "about": "a switch's boot reduced to the chip's spanning-tree objects (stp-boot-objects.py); "
             "times in seconds after the switch create",
    "default_stp": default_stp,
    "events": events,
    "kernel_link": dict(sorted(kernel.items())),
    "mstpd": dict(sorted(mstpd_out.items())),
    "l2d": l2d,
}, sys.stdout, indent=None, separators=(",", ":"))
sys.stdout.write("\n")
