#!/usr/bin/env python3
"""stp-boot-order.py <sairedis.rec[.gz]>... [hold=<oid>]

Reads orchagent's SAI call recording and reports, for the last boot in it
(the last switch create), where each VLAN sat in spanning-tree terms from its
creation on: the default STP instance (every port forwards), a holding
instance (no STP port: nothing forwards) or an instance of its own.
Read-only; prints a timeline and whether any VLAN with a member was ever in
the default instance.
"""
import gzip
import sys

files = [a for a in sys.argv[1:] if not a.startswith("hold=")]
hold_arg = next((a[5:] for a in sys.argv[1:] if a.startswith("hold=")), "")


def lines():
    for f in files:
        op = gzip.open if f.endswith(".gz") else open
        with op(f, "rt", errors="replace") as fh:
            for ln in fh:
                yield ln.rstrip("\n")


def new_state():
    return dict(start=None, default_stp=None, default_vlan=None, vlans={}, vid={}, members={},
                stps={}, stp_ports={}, events=[], first_up=None, first_admin=None, first_fwd=None,
                bad_member_creates=0, last_g=None, ups=0)


st = new_state()
for ln in lines():
    p = ln.split("|")
    if len(p) < 3:
        continue
    ts, op = p[0], p[1]
    if op == "c" and p[2].startswith("SAI_OBJECT_TYPE_SWITCH:"):
        st = new_state()
        st["start"] = ts
        continue
    if op == "g":
        st["last_g"] = p[2:]
        continue
    if op == "G":
        for a in p[3:]:
            if a.startswith("SAI_SWITCH_ATTR_DEFAULT_STP_INST_ID="):
                st["default_stp"] = a.split("=", 1)[1]
            if a.startswith("SAI_SWITCH_ATTR_DEFAULT_VLAN_ID="):
                st["default_vlan"] = a.split("=", 1)[1]
        continue
    if op == "n":
        if p[2] == "port_state_change" and "SAI_PORT_OPER_STATUS_UP" in ln:
            st["ups"] += 1
            if st["first_up"] is None:
                st["first_up"] = ts
                st["events"].append((ts, "first port oper up"))
        continue
    if op not in ("c", "s", "r"):
        continue
    typ, _, oid = p[2].partition(":")
    attrs = dict(a.split("=", 1) for a in p[3:] if "=" in a)
    if typ == "SAI_OBJECT_TYPE_PORT" and op == "s" and attrs.get("SAI_PORT_ATTR_ADMIN_STATE") == "true":
        if st["first_admin"] is None:
            st["first_admin"] = ts
            st["events"].append((ts, "first port admin up"))
    elif typ == "SAI_OBJECT_TYPE_STP":
        if op == "c":
            st["stps"][oid] = ts
            st["events"].append((ts, "STP instance %s created (%d VLANs exist)" % (oid, len(st["vid"]))))
        elif op == "r":
            st["stps"].pop(oid, None)
            st["events"].append((ts, "STP instance %s removed" % oid))
    elif typ == "SAI_OBJECT_TYPE_VLAN":
        if op == "c":
            vid = attrs.get("SAI_VLAN_ATTR_VLAN_ID", "?")
            inst = attrs.get("SAI_VLAN_ATTR_STP_INSTANCE", st["default_stp"])
            st["vid"][oid] = vid
            st["vlans"][oid] = dict(vid=vid, created=ts, hist=[(ts, inst)], members=0, first_member=None,
                                    member_in_default=[])
        elif op == "s" and "SAI_VLAN_ATTR_STP_INSTANCE" in attrs and oid in st["vlans"]:
            st["vlans"][oid]["hist"].append((ts, attrs["SAI_VLAN_ATTR_STP_INSTANCE"]))
        elif op == "r":
            st["vlans"].pop(oid, None)
    elif typ == "SAI_OBJECT_TYPE_VLAN_MEMBER":
        if op == "c":
            v = attrs.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID")
            st["members"][oid] = v
            if v in st["vlans"]:
                d = st["vlans"][v]
                d["members"] += 1
                if d["first_member"] is None:
                    d["first_member"] = ts
                if d["hist"][-1][1] == st["default_stp"]:
                    st["bad_member_creates"] += 1
        elif op == "r":
            v = st["members"].pop(oid, None)
            if v in st["vlans"]:
                st["vlans"][v]["members"] -= 1
    elif typ == "SAI_OBJECT_TYPE_STP_PORT":
        s = attrs.get("SAI_STP_PORT_ATTR_STATE", "")
        if op in ("c", "s") and s.endswith("FORWARDING") and st["first_fwd"] is None:
            st["first_fwd"] = ts
            st["events"].append((ts, "first STP port set FORWARDING"))

d = st
print("boot (switch create):", d["start"])
print("default STP instance:", d["default_stp"], " default VLAN:", d["default_vlan"])
# the holding instance: the one VLANs are put in at creation, other than the default
firsts = {}
for v in d["vlans"].values():
    if len(v["hist"]) > 1:
        firsts[v["hist"][1][1]] = firsts.get(v["hist"][1][1], 0) + 1
hold = hold_arg or next((k for k, n in sorted(firsts.items(), key=lambda x: -x[1]) if n > 1), "")
print("holding instance:", hold or "(none seen)", "(given)" if hold_arg else "(inferred: the instance several VLANs went to first)")


def name(inst):
    if inst == d["default_stp"]:
        return "DEFAULT"
    if hold and inst == hold:
        return "hold"
    return "own"


print()
print("%-6s %-27s %-27s %s" % ("VLAN", "created", "first member", "instance history"))
bad = []
for oid, v in sorted(d["vlans"].items(), key=lambda x: int(x[1]["vid"]) if x[1]["vid"].isdigit() else 0):
    h = v["hist"]
    hist = " -> ".join("%s@%s" % (name(i), t[11:23]) for t, i in h)
    print("%-6s %-27s %-27s %s" % (v["vid"], v["created"], v["first_member"] or "-", hist))
    # windows in the default instance with at least one member (from the first member on)
    if v["first_member"]:
        for k, (t, i) in enumerate(h):
            end = h[k + 1][0] if k + 1 < len(h) else None
            if i == d["default_stp"] and (end is None or end > v["first_member"]):
                bad.append((v["vid"], max(t, v["first_member"]), end or "end of recording"))
print()
for ts, what in sorted(d["events"])[:60]:
    if "STP instance" in what and "created" in what and d["first_fwd"] and ts > d["first_fwd"] and hold not in what:
        continue
    print(ts, what)
print()
print("port oper-up notifications:", d["ups"], " first:", d["first_up"])
print("VLAN members created while their VLAN was in the default instance:", d["bad_member_creates"])
if bad:
    print("VLANS WITH A MEMBER IN THE DEFAULT INSTANCE:")
    for vid, a, b in bad:
        print("  Vlan%s from %s to %s" % (vid, a, b))
else:
    print("no VLAN with a member was in the default instance at any moment of this boot")
