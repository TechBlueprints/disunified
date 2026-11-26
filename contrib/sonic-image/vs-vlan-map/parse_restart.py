# parse_restart.py <monitor> <vid>: after a swss restart, the chip's order for one VLAN (VS, sonic.md 11.44)
import re, shlex, sys
mon, vid = sys.argv[1], sys.argv[2]
vlan_oid, t0, ev = None, None, []
for line in open(mon, errors="replace"):
    m = re.match(r'^(\d+\.\d+) \[(\d+) ([^\]]+)\] (.*)$', line.strip())
    if not m:
        continue
    t, db, rest = float(m.group(1)), m.group(2), m.group(4)
    try:
        w = shlex.split(rest)
    except ValueError:
        continue
    if not w or w[0] != "HSET" or len(w) < 4:
        continue
    key, f = w[1], dict(zip(w[2::2], w[3::2]))
    if db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN:") and f.get("SAI_VLAN_ATTR_VLAN_ID") == vid:
        vlan_oid, t0 = key.split(":", 2)[2], t
        ev = [(t, "ASIC_DB VLAN created (default STP instance)")]
    elif vlan_oid and db == "1" and key.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:") and f.get("SAI_VLAN_MEMBER_ATTR_VLAN_ID") == vlan_oid:
        ev.append((t, "ASIC_DB VLAN_MEMBER created"))
    elif vlan_oid and db == "1" and key.endswith(vlan_oid) and "SAI_VLAN_ATTR_STP_INSTANCE" in f:
        ev.append((t, "ASIC_DB VLAN SAI_VLAN_ATTR_STP_INSTANCE set"))
    elif vlan_oid and db == "0" and key.startswith("_STP_PORT_STATE_TABLE:") and key.endswith(":" + vid):
        ev.append((t, "APPL_DB STP_PORT_STATE_TABLE %s state %s (l2d)" % (key.split(":")[1], f.get("state"))))
    elif vlan_oid and db == "0" and key == "_STP_VLAN_INSTANCE_TABLE:Vlan" + vid:
        ev.append((t, "APPL_DB STP_VLAN_INSTANCE_TABLE:Vlan%s (l2d)" % vid))
first_member = mapped = None
for t, what in ev:
    print("%+8.3f s  %s" % (t - t0, what))
    if what == "ASIC_DB VLAN_MEMBER created" and first_member is None:
        first_member = t
    if what.startswith("ASIC_DB VLAN SAI_VLAN_ATTR_STP_INSTANCE") and mapped is None:
        mapped = t
if first_member and mapped:
    print("member in the chip before the VLAN's own instance: %.3f s" % max(0.0, mapped - first_member))
