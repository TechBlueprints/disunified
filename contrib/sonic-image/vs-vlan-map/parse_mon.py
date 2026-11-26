# parse_mon.py <monitor> <vid>: the ASIC_DB order of one runtime VLAN from a redis MONITOR (VS, sonic.md 11.44)
import re, shlex, sys
mon, vid = sys.argv[1], sys.argv[2]
ev = []
vlan_oid = None
t0 = None
for line in open(mon, errors="replace"):
    m = re.match(r'^(\d+\.\d+) \[(\d+) ([^\]]+)\] (.*)$', line.strip())
    if not m:
        continue
    t, db, src, rest = float(m.group(1)), m.group(2), m.group(3), m.group(4)
    try:
        w = shlex.split(rest)
    except ValueError:
        continue
    if not w or w[0] != "HSET" or len(w) < 3:
        continue
    key = w[1]
    if db == "4" and key == "VLAN|Vlan" + vid:
        t0 = t0 or t
        ev.append((t, "CONFIG_DB VLAN|Vlan%s (config vlan add)" % vid))
    elif db == "4" and key.startswith("VLAN_MEMBER|Vlan%s|" % vid):
        ev.append((t, "CONFIG_DB %s (config vlan member add)" % key))
    elif db == "0" and key == "_STP_VLAN_INSTANCE_TABLE:Vlan" + vid:
        ev.append((t, "APPL_DB STP_VLAN_INSTANCE_TABLE:Vlan%s stp_instance %s (l2d)" % (vid, w[3] if len(w) > 3 else "")))
    elif db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN:"):
        f = dict(zip(w[2::2], w[3::2]))
        if f.get("SAI_VLAN_ATTR_VLAN_ID") == vid:
            vlan_oid = key.split(":", 2)[2]
            ev.append((t, "ASIC_DB VLAN created (default STP instance)"))
        elif vlan_oid and key.endswith(vlan_oid) and "SAI_VLAN_ATTR_STP_INSTANCE" in f:
            ev.append((t, "ASIC_DB VLAN SAI_VLAN_ATTR_STP_INSTANCE set (its own instance)"))
    elif db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:"):
        f = dict(zip(w[2::2], w[3::2]))
        if vlan_oid and f.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID") == vlan_oid:
            ev.append((t, "ASIC_DB VLAN_MEMBER created"))
ev.sort()
seen = set()
member = mapped = None
for t, what in ev:
    if what in seen:
        continue
    seen.add(what)
    print("%+8.3f s  %s" % (t - t0, what))
    if what == "ASIC_DB VLAN_MEMBER created":
        member = t
    if what.startswith("ASIC_DB VLAN SAI_VLAN_ATTR_STP_INSTANCE"):
        mapped = t
if member and mapped:
    print("window (member in the chip before the VLAN's own instance): %.3f s" % max(0.0, mapped - member))
