# parse_hold.py <monitor> [label]: every VLAN's STP instance in the chip over a Redis MONITOR
# (VS, docs/drivers/sonic.md 11.45), reduced to the writes that order it: syncd's ASIC_DB VLAN,
# VLAN_MEMBER and STP objects and SAI_VLAN_ATTR_STP_INSTANCE, orchagent's STATE_DB hold_instance,
# the CONFIG_DB hold row, and l2d's APPL_DB STP_VLAN_INSTANCE_TABLE rows.
#
# Each VLAN's instance is one of: "default" (no SAI_VLAN_ATTR_STP_INSTANCE, or the default STP
# object), "held" (the holding instance orchagent published), "own" (any other: l2d's mapping).
# Prints a timeline (seconds after the first line) and, per VLAN, how long it had a member while
# in the default instance ("member in default"), which with the hold on must be 0.
import re
import shlex
import sys

mon = sys.argv[1]
label = sys.argv[2] if len(sys.argv) > 2 else mon
t0 = None
hold = set()          # holding-instance oids ever published
default_oid = None    # the default STP object, if the capture shows it (COLDVIDS)
vid_of = {}           # VLAN oid -> vid
inst = {}             # VLAN oid -> current STP instance oid ("" = none)
members = {}          # VLAN oid -> set of member oids
member_vlan = {}      # member oid -> VLAN oid
since = {}            # VLAN oid -> time it last became (member and default)
in_default = {}       # vid -> seconds with a member in the default instance
first_member = {}
out = []


def cls(o):
    st = inst.get(o, "")
    if not st or st == default_oid:
        return "default"
    if st in hold:
        return "held"
    return "own"


def note(t, what):
    out.append("%+9.3f s  %s" % (t - t0, what))


def account(t, o):
    """Close or open the VLAN's member-in-default interval at time t."""
    bad = cls(o) == "default" and members.get(o)
    if bad and o not in since:
        since[o] = t
    elif not bad and o in since:
        v = vid_of.get(o, "?")
        in_default[v] = in_default.get(v, 0.0) + (t - since.pop(o))


for line in open(mon, errors="replace"):
    m = re.match(r'^(\d+\.\d+) \[(\d+) ([^\]]+)\] (.*)$', line.strip())
    if not m:
        continue
    t, db, src, rest = float(m.group(1)), m.group(2), m.group(3), m.group(4)
    start = src == "mon.sh"  # mon.sh's lines: what was there when the capture began
    try:
        w = shlex.split(rest)
    except ValueError:
        continue
    if not w:
        continue
    cmd = w[0].upper()
    if t0 is None:
        t0 = t
    key = w[1] if len(w) > 1 else ""
    f = dict(zip(w[2::2], w[3::2])) if cmd == "HSET" else {}
    if db == "1" and cmd == "HSET" and key == "COLDVIDS":
        for oid, typ in f.items():
            if typ == "SAI_OBJECT_TYPE_STP":
                default_oid = oid
    elif db == "6" and cmd == "HSET" and key == "STP_TABLE|GLOBAL" and "hold_instance" in f:
        hold.add(f["hold_instance"])
        note(t, "STATE_DB hold_instance %s (%s)" % (f["hold_instance"], "at the start" if start else "orchagent: the holding instance"))
    elif db == "6" and cmd == "HDEL" and key == "STP_TABLE|GLOBAL" and "hold_instance" in w[2:]:
        note(t, "STATE_DB hold_instance removed")
    elif db == "4" and key == "STP_EXTERNAL|GLOBAL" and cmd in ("HSET", "DEL", "HDEL"):
        note(t, "CONFIG_DB STP_EXTERNAL|GLOBAL %s %s" % (cmd, " ".join(w[2:])))
    elif db == "0" and key.startswith("_STP_VLAN_INSTANCE_TABLE:") and cmd == "HSET":
        note(t, "APPL_DB %s stp_instance %s (l2d)" % (key[1:], f.get("stp_instance", "")))
    elif db == "0" and key == "STP_VLAN_INSTANCE_TABLE_DEL_SET" and cmd == "SADD":
        # a ProducerStateTable DEL (the consumer's own DEL of the "_" key is not one)
        note(t, "APPL_DB STP_VLAN_INSTANCE_TABLE:%s removed (l2d)" % w[2])
    elif db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_STP:") and cmd in ("HSET", "DEL"):
        note(t, "ASIC_DB STP object %s %s" % (key.split(":", 2)[2], "created" if cmd == "HSET" else "removed"))
    elif db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN:"):
        o = key.split(":", 2)[2]
        if cmd == "DEL":
            account(t, o)
            note(t, "ASIC_DB Vlan%s removed" % vid_of.get(o, "?"))
            inst.pop(o, None)
            continue
        if cmd != "HSET":
            continue
        if "SAI_VLAN_ATTR_VLAN_ID" in f and o not in vid_of:
            vid_of[o] = f["SAI_VLAN_ATTR_VLAN_ID"]
            inst[o] = f.get("SAI_VLAN_ATTR_STP_INSTANCE", "")
            note(t, "ASIC_DB Vlan%s %s (%s)" % (vid_of[o], "there at the start" if start else "created", cls(o)))
        elif "SAI_VLAN_ATTR_STP_INSTANCE" in f:
            inst[o] = f["SAI_VLAN_ATTR_STP_INSTANCE"]
            note(t, "ASIC_DB Vlan%s SAI_VLAN_ATTR_STP_INSTANCE -> %s" % (vid_of.get(o, "?"), cls(o)))
        account(t, o)
    elif db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:"):
        mo = key.split(":", 2)[2]
        if cmd == "HSET" and "SAI_VLAN_MEMBER_ATTR_VLAN_ID" in f:
            o = f["SAI_VLAN_MEMBER_ATTR_VLAN_ID"]
            member_vlan[mo] = o
            members.setdefault(o, set()).add(mo)
            v = vid_of.get(o, "?")
            if v not in first_member:
                first_member[v] = t
                note(t, "ASIC_DB Vlan%s first member (VLAN %s)" % (v, cls(o)))
            account(t, o)
        elif cmd == "DEL" and mo in member_vlan:
            o = member_vlan.pop(mo)
            members.get(o, set()).discard(mo)
            account(t, o)
end = t if t0 is not None else 0.0
for o in list(since):  # still a member in the default instance when the capture ends
    v = vid_of.get(o, "?")
    in_default[v] = in_default.get(v, 0.0) + (end - since.pop(o))
print("## " + label)
for line in out:
    print(line)
for v in sorted(set(list(first_member) + list(in_default)), key=lambda x: (len(x), x)):
    print("Vlan%s member in default: %.3f s" % (v, in_default.get(v, 0.0)))
held = sorted(vid_of[o] for o in vid_of if o in inst and cls(o) == "held")
if held:
    print("held at the end: " + ", ".join("Vlan" + v for v in held))
