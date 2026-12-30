# Runs disunified-l2d's DHCP rate detector (l2d.py's DhcpRate) without a
# switch: its packet filter through a small classic-BPF interpreter and its
# classifier on real frames, its per-second accounting, and its CoPP writes
# against a recording stand-in for the databases. Prints one line per check:
# "ok <what>" or "FAIL <what>: <detail>".
#
# The CoPP part also runs against a model of coppmgr and orchagent written
# from the 202511 source (cfgmgr/coppmgr.cpp: the pending group, addTrap,
# the group cache; orchagent's trap needing its group's action), started
# from the DX010's rows of 2026-12-05 (the second fixture): the old order
# must fail as the switch did, the seating must install the copy.
#
# usage: python3 l2d_dhcp_rate.py <l2d.py> <frames fixture> <copp fixture>
import importlib.util
import struct
import sys
import types


class _Stub(object):
    def __init__(self, *args, **kwargs):
        pass

    def __getattr__(self, name):
        return lambda *args, **kwargs: None


sw = types.ModuleType("swsscommon.swsscommon")
for name in ("DBConnector", "ProducerStateTable", "Table", "SubscriberStateTable", "Select", "FieldValuePairs"):
    setattr(sw, name, _Stub)
sw.FieldValuePairs = list
pkg = types.ModuleType("swsscommon")
pkg.swsscommon = sw
sys.modules["swsscommon"], sys.modules["swsscommon.swsscommon"] = pkg, sw

spec = importlib.util.spec_from_file_location("l2d", sys.argv[1])
l2d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(l2d)
logs = []
l2d.log = lambda m, prio=0: logs.append(m)
l2d.COPP_CFG = "/nonexistent"  # the stock trap ids
frames = [bytes.fromhex(l) for l in open(sys.argv[2]).read().split("\n") if l and not l.startswith("#")]


def check(what, cond, detail=""):
    print(("ok " if cond else "FAIL ") + what + ("" if cond else ": " + str(detail)))


def bpf(prog, pkt):
    """The subset of classic BPF the filter uses (net/core/filter.c)."""
    a = x = pc = 0
    while True:
        code, jt, jf, k = prog[pc]
        pc += 1
        if code == 0x28:    # ldh abs
            if k + 2 > len(pkt): return 0
            a = struct.unpack("!H", pkt[k:k + 2])[0]
        elif code == 0x30:  # ldb abs
            if k + 1 > len(pkt): return 0
            a = pkt[k]
        elif code == 0x48:  # ldh ind
            if x + k + 2 > len(pkt): return 0
            a = struct.unpack("!H", pkt[x + k:x + k + 2])[0]
        elif code == 0xB1:  # ldxb 4*([k]&0xf)
            if k + 1 > len(pkt): return 0
            x = (pkt[k] & 0x0F) * 4
        elif code == 0x15:  # jeq
            pc += jt if a == k else jf
        elif code == 0x45:  # jset
            pc += jt if a & k else jf
        elif code == 0x05:  # ja
            pc += k
        elif code == 0x06:  # ret
            return k
        else:
            raise ValueError("opcode %#x" % code)


def untag(f):
    return f[:12] + f[16:]


def setbyte(f, i, v):
    return f[:i] + bytes([v]) + f[i + 1:]


F = l2d.DhcpRate.FILTER
P = 18 + 20 + 8  # the BOOTP header in the tagged fixture frames
for i, f in enumerate(frames):
    check("frame %d tagged passes the filter" % i, bpf(F, f) == 256, bpf(F, f))
    check("frame %d untagged passes the filter" % i, bpf(F, untag(f)) == 256)
    check("frame %d is a client request" % i, l2d.DhcpRate.classify(f) and l2d.DhcpRate.classify(untag(f)))
f = frames[0]
check("a reply (to port 68) is filtered out", bpf(F, f[:18 + 20 + 2] + b"\x00\x44" + f[18 + 20 + 4:]) == 0)
check("a fragment is filtered out", bpf(F, setbyte(f, 18 + 7, 1)) == 0)
check("TCP is filtered out", bpf(F, setbyte(f, 18 + 9, 6)) == 0)
check("ARP is filtered out", bpf(F, f[:16] + b"\x08\x06" + f[18:]) == 0)
check("a BOOTREPLY is not counted", not l2d.DhcpRate.classify(setbyte(f, P, 2)))
check("a relayed request (giaddr set) is not counted", not l2d.DhcpRate.classify(setbyte(f, P + 24, 192)))
check("a truncated frame is not counted", not l2d.DhcpRate.classify(f[:P + 10]))


class Tbl(object):
    def __init__(self, name, rec):
        self.name, self.rec = name, rec

    def set(self, key, fvs):
        self.rec.append(("set", self.name, key, dict(fvs)))

    def _del(self, key):
        self.rec.append(("del", self.name, key))


class FakeDB(object):
    def __init__(self):
        self.rec, self.rows = [], {}
        self.cfg, self.state = "CONFIG_DB", "STATE_DB"
        self.copp_group = Tbl("COPP_GROUP", self.rec)
        self.copp = Tbl("COPP_TRAP", self.rec)

    def hgetall(self, conn, key):
        return dict(self.rows.get(key, {}))

    def keys(self, conn, pattern):
        return [k for k in self.rows if k.startswith(pattern.rstrip("*"))]

    def apply(self):
        for r in self.rec:
            key = (r[1] + "|" + r[2]) if r[1].startswith("COPP") else r[2]
            if r[0] == "set":
                self.rows[key] = r[3]
            else:
                self.rows.pop(key, None)


db = FakeDB()
# The DX010 as read 2026-11-24 (docs/drivers/sonic.md 11.42): the feature
# off by hand, orchagent synchronous.
db.rows["FEATURE|dhcp_relay"] = {"state": "disabled"}
db.rows["DEVICE_METADATA|localhost"] = {"synchronous_mode": "enable"}
g = l2d.DhcpRate(db)
g.table = Tbl("DUI_DHCP_RATE_TABLE", db.rec)
class FakeSock(object):
    def close(self):
        pass


g.open = lambda: setattr(g, "sock", FakeSock())
conf = l2d.DhcpRate.load({"enabled": True, "threshold": 300, "rate": 600})
real_time = l2d.time.time
clock = [5000.0]
l2d.time.time = lambda: clock[0]


def later(sec=l2d.SYNC):
    clock[0] += sec


g.configure(conf)
sets = [(r[1], r[2]) for r in db.rec if r[0] == "set"]
check("the group goes alone first", sets == [("COPP_GROUP", "dui_dhcp")], sets)
later(1)
g.configure(conf)
check("the trap waits a full sync", len(db.rec) == 1, db.rec)
later(1)
g.configure(conf)
sets = [(r[1], r[2]) for r in db.rec if r[0] == "set"]
check("the group goes before the trap", sets == [("COPP_GROUP", "dui_dhcp"), ("COPP_TRAP", "dhcp_relay")], sets)
check("the group is the ECS's shape at the configured rate, copying, never trapping",
      db.rec[0][3] == {"cbs": "600", "cir": "600", "meter_type": "packets", "mode": "sr_tcm", "queue": "3",
                       "red_action": "drop", "trap_action": "copy", "trap_priority": "3"}, db.rec[0][3])
check("the trap is DHCPv4 alone, installed whatever FEATURE|dhcp_relay says",
      db.rec[1][3] == {"always_enabled": "true", "trap_ids": "dhcp", "trap_group": "dui_dhcp"}, db.rec[1][3])
check("no warning about the feature", not any("FEATURE" in m for m in logs), logs)
db.apply()
del db.rec[:]
g.configure(conf)
check("a second sync writes nothing", db.rec == [], db.rec)

# The trap read back 10 s on: coppmgr's and orchagent's STATE_DB report.
later(11)
db.rows["COPP_TRAP_TABLE|dhcp"] = {"hw_status": "installed"}
g.configure(conf)
check("the installed copy is logged", any("installed as a copy" in m for m in logs), logs)
del logs[:]
g.configure(conf)
check("the read-back runs once per write", not any("installed" in m for m in logs), logs)

# The capture's row (the image's trap moved by an earlier l2d) is replaced.
db.rows["COPP_GROUP|queue3_group1"] = dict(db.rows.pop("COPP_GROUP|dui_dhcp"), trap_action="trap")
db.rows["COPP_TRAP|dhcp_relay"] = {"trap_group": "queue3_group1", "trap_ids": "dhcp,dhcpv6"}
del db.rec[:]
for _ in range(4):
    g.configure(conf)
    later()
check("an earlier l2d's trapping rows: both out, then the group, then the trap",
      [(r[0], r[1], r[3].get("trap_action") if r[0] == "set" else None,
        r[3].get("always_enabled") if r[0] == "set" else None) for r in db.rec] ==
      [("del", "COPP_TRAP", None, None), ("del", "COPP_GROUP", None, None),
       ("set", "COPP_GROUP", "copy", None), ("set", "COPP_TRAP", None, "true")], db.rec)
db.apply()
check("the earlier name's group is the one that goes, the driver's own the one that comes",
      [r[2] for r in db.rec if r[1] == "COPP_GROUP"] == ["queue3_group1", "dui_dhcp"] and
      "COPP_GROUP|queue3_group1" not in db.rows, db.rec)
# 202611's own fields under that name (an operator's copy of the image's row) are not ours to delete.
db.rows["COPP_GROUP|queue3_group1"] = dict(db.rows["COPP_GROUP|dui_dhcp"], trap_action="trap", trap_priority="4")
check("a queue3_group1 row that is not an earlier l2d's is left alone", not g.old_group())
del db.rows["COPP_GROUP|queue3_group1"]
db.rows["COPP_TRAP_TABLE|dhcp"] = {"hw_status": "not-installed"}
later(11)
del logs[:]
g.configure(conf)
check("a refused copy is said once the retry is spent", any("not-installed" in m and "forwarded" in m for m in logs),
      logs)
l2d.time.time = real_time

# An asynchronous orchagent: a refused trap would throw in syncd, so
# nothing is trapped and our rows go.
adb = FakeDB()
adb.rows["COPP_GROUP|dui_dhcp"] = dict(db.rows["COPP_GROUP|dui_dhcp"])
adb.rows["COPP_TRAP|dhcp_relay"] = dict(db.rows["COPP_TRAP|dhcp_relay"])
a = l2d.DhcpRate(adb)
a.open = lambda: setattr(a, "sock", FakeSock())
del logs[:]
a.configure(conf)
check("asynchronous: the trap row goes, nothing is written",
      [(r[0], r[1]) for r in adb.rec] == [("del", "COPP_TRAP")], adb.rec)
check("asynchronous: no socket", a.sock is None)
check("asynchronous: said once", sum("synchronous" in m for m in logs) == 1, logs)
a.configure(conf)
check("asynchronous: said only once", sum("synchronous" in m for m in logs) == 1, logs)

# accounting: 450 requests in one second, 150 in the next, 301, then 300 on
# another port: 150 + 1 over the threshold, peak 450, Ethernet4 nothing.
for sec, port, n in ((100, "Ethernet0", 450), (101, "Ethernet0", 150), (102, "Ethernet0", 301), (103, "Ethernet4", 300)):
    for _ in range(n):
        g.note(port, sec)
g.close_second()
rows = [r for r in db.rec if r[1] == "DUI_DHCP_RATE_TABLE"]
last = rows[-1] if rows else None
check("the count is the excess over 300 in each second",
      last == ("set", "DUI_DHCP_RATE_TABLE", "Ethernet0", {"last": "102", "over": "151", "peak": "450"}), last)
check("a port at the threshold is not counted", all(r[2] != "Ethernet4" for r in rows), rows)
check("one log line per episode", sum("received" in m for m in logs) == 1, logs)

del db.rec[:]
off = l2d.DhcpRate.load({"enabled": False})
l2d.time.time = lambda: 1000.0
g.configure(off)
check("stopping deletes the trap row first", [(r[0], r[1]) for r in db.rec] == [("del", "COPP_TRAP")], db.rec)
db.apply()
del db.rec[:]
l2d.time.time = lambda: 1003.0
g.configure(off)
check("the group goes after coppmgr moved the trap back", [(r[0], r[1]) for r in db.rec] == [("del", "COPP_GROUP")],
      db.rec)


# --- Against coppmgr and orchagent --------------------------------------------
# A model of the 202511 source's paths these rows take (cfgmgr/coppmgr.cpp:
# checkTrapGroupPending, isTrapIdDisabled, getTrapGroupTrapIds, addTrap,
# doCoppGroupTask's cache of the group's fields, doCoppTrapTask's SET and DEL
# with the init rows restored; orchagent's processCoppRule creating a group
# from what APPL_DB holds and a trap from its group's action).
cap = {}
cur = None
for line in open(sys.argv[3]):
    line = line.rstrip("\n")
    if line.startswith("# ") and ("_DB " in line or line.startswith("# syslog")):
        cur = line[2:]
        cap[cur] = []
    elif cur and not line.startswith("#"):
        cap[cur].append(line)
image_q43 = eval(cap["APPL_DB COPP_TABLE:queue4_group3"][0])  # the image's group, as the switch holds it
image_q43.pop("trap_ids")


class Orch(object):
    def __init__(self, refuse_copy=False):
        self.groups, self.traps, self.failed, self.refuse_copy = {}, {}, [], refuse_copy

    def group_set(self, g, fv):
        grp = self.groups.setdefault(g, {})
        grp.update({k: v for k, v in fv.items() if k != "trap_ids"})
        if "trap_ids" not in fv:
            return
        want = set(i for i in fv["trap_ids"].split(",") if i)
        for i in [i for i, gg in self.traps.items() if gg[0] == g and i not in want]:
            del self.traps[i]
        for i in want:
            act = grp.get("trap_action")
            if act is None or (act == "copy" and self.refuse_copy):
                self.failed.append(i)  # SAI_STATUS_MANDATORY_ATTRIBUTE_MISSING, or the SAI's refusal
            else:
                self.traps[i] = (g, act)

    def group_del(self, g):
        for i in [i for i, gg in self.traps.items() if gg[0] == g]:
            del self.traps[i]
        self.groups.pop(g, None)


class Coppmgr(object):
    INIT_GROUPS = {"queue4_group3": dict(image_q43)}
    INIT_TRAPS = {"dhcp_relay": ("queue4_group3", "dhcp,dhcpv6", "false"),
                  "lldp": ("queue4_group3", "lldp", "true"), "udld": ("queue4_group3", "udld", "true")}

    def __init__(self, cfg, feature=False, refuse_copy=False):
        self.feature = {"dhcp_relay": feature}
        self.orch = Orch(refuse_copy)
        self.appl, self.conf, self.idgroup, self.gfvs = {}, {}, {}, {g: dict(fv) for g, fv in self.INIT_GROUPS.items()}
        for k, (g, ids, a) in self.INIT_TRAPS.items():  # mergeConfig: the user's row wins
            self.conf[k] = [g, ids, a]
        for key, fv in cfg.items():
            t, name = key.split("|", 1)
            if t == "COPP_GROUP":
                self.gfvs[name] = dict(self.gfvs.get(name, {}), **fv)
            else:
                self.conf[name] = [fv.get("trap_group", ""), fv.get("trap_ids", ""), fv.get("always_enabled", "false")]
        for k, c in self.conf.items():
            for i in c[1].split(","):
                self.idgroup[i] = c[0]
        for g, fv in self.gfvs.items():  # start: every group in use goes whole
            if not self.pending(g):
                self.appl_set(g, dict(fv, trap_ids=self.ids(g)))

    def disabled(self, i):
        for k, c in self.conf.items():
            if i in c[1]:  # the source's find(): a substring
                if c[2] == "true" or self.feature.get(k):
                    return False
        return True

    def pending(self, g):
        traps = [i for i, gg in self.idgroup.items() if gg == g]
        return bool(traps) and all(self.disabled(i) for i in traps)

    def ids(self, g):
        return ",".join(sorted(i for i, gg in self.idgroup.items() if gg == g and not self.disabled(i)))

    def appl_set(self, g, fv):
        self.appl.setdefault(g, {}).update(fv)
        self.orch.group_set(g, fv)

    def add_trap(self, ids, g):
        for i in ids.split(","):
            self.idgroup[i] = g
        if not self.pending(g):
            self.appl_set(g, {"trap_ids": self.ids(g)})  # the trap ids alone

    def group_set(self, g, fv):
        fv = dict(fv)
        t = self.ids(g)
        if t:
            fv["trap_ids"] = t
        cached = self.gfvs.get(g)
        mod = dict(fv) if cached is None else \
            {k: v for k, v in fv.items() if k == "trap_ids" or k not in cached or cached[k] != v}
        if not self.pending(g) and mod:
            self.appl_set(g, mod)
        self.gfvs.setdefault(g, {}).update({k: v for k, v in fv.items() if k != "trap_ids"})

    def group_del(self, g):
        if not self.pending(g):
            self.appl.pop(g, None)
            self.orch.group_del(g)
        self.gfvs.pop(g, None)
        if g in self.INIT_GROUPS:  # the image's own group comes back whole
            self.gfvs[g] = dict(self.INIT_GROUPS[g])
            if not self.pending(g):
                self.appl_set(g, dict(self.gfvs[g], trap_ids=self.ids(g)))

    def trap_set(self, k, fv):
        present = k in self.conf
        g, ids, a = self.conf[k] if present else ("", "", "false")
        g, ids, a = fv.get("trap_group", g), fv.get("trap_ids", ids), fv.get("always_enabled", a)
        if present and [g, ids, a] == self.conf[k]:
            return
        if present and g == self.conf[k][0] and ids == self.conf[k][1]:
            self.conf[k][2] = a
            if a == "true" and not self.feature.get(k):
                self.add_trap(ids, g)
            return
        old = self.conf[k][0] if present else None
        if present:
            for i in self.conf[k][1].split(","):
                self.idgroup.pop(i, None)
        self.conf[k] = [g, ids, a]
        self.add_trap(ids, g)
        if present and old != g and not self.pending(old):
            self.appl_set(old, {"trap_ids": self.ids(old)})

    def trap_del(self, k):
        if k in self.conf:
            g = self.conf.pop(k)
            for i in g[1].split(","):
                self.idgroup.pop(i, None)
            if g[0] and not self.pending(g[0]):
                self.appl_set(g[0], {"trap_ids": self.ids(g[0])})
        if k in self.INIT_TRAPS:
            g, ids, a = self.INIT_TRAPS[k]
            self.conf[k] = [g, ids, a]
            if a == "true" or self.feature.get(k):
                self.add_trap(ids, g)


class Coppmgr202611(Coppmgr):
    """202611's copp_cfg.json (the lab VS, 2026-12-29): LLDP and UDLD in a group named queue3_group1."""
    INIT_GROUPS = {"queue4_group3": dict(image_q43),
                   "queue3_group1": dict(image_q43, queue="3", trap_action="trap", trap_priority="4")}
    INIT_TRAPS = {"dhcp_relay": ("queue4_group3", "dhcp,dhcpv6", "false"),
                  "lldp": ("queue3_group1", "lldp", "true"), "udld": ("queue3_group1", "udld", "true")}


class MTbl(object):
    def __init__(self, sw_, kind):
        self.sw, self.kind = sw_, kind

    def set(self, key, fvs):
        fv = dict(fvs)
        self.sw.rows[self.kind + "|" + key] = fv
        (self.sw.cm.group_set if self.kind == "COPP_GROUP" else self.sw.cm.trap_set)(key, fv)

    def _del(self, key):
        self.sw.rows.pop(self.kind + "|" + key, None)
        (self.sw.cm.group_del if self.kind == "COPP_GROUP" else self.sw.cm.trap_del)(key)


class Switch(object):
    """CONFIG_DB rows through the model; STATE_DB's trap status from its orchagent."""
    def __init__(self, cfg, **kw):
        self.cfg, self.state = "CONFIG_DB", "STATE_DB"
        self.rows = dict(cfg)
        self.rows["FEATURE|dhcp_relay"] = {"state": "enabled" if kw.get("feature") else "disabled"}
        self.rows["DEVICE_METADATA|localhost"] = {"synchronous_mode": "enable"}
        self.cm = kw.pop("cls", Coppmgr)(cfg, **kw)
        self.copp_group, self.copp = MTbl(self, "COPP_GROUP"), MTbl(self, "COPP_TRAP")

    def hgetall(self, conn, key):
        if key == "COPP_TRAP_TABLE|dhcp":
            return {"hw_status": "installed"} if "dhcp" in self.cm.orch.traps else {}
        return dict(self.rows.get(key, {}))

    def keys(self, conn, pattern):
        return []


def run(sw_, n=20):
    d = l2d.DhcpRate(sw_)
    d.table = Tbl("DUI_DHCP_RATE_TABLE", [])
    d.open = lambda: setattr(d, "sock", FakeSock())
    for _ in range(n):
        d.configure(conf)
        later()
    return d


l2d.time.time = lambda: clock[0]
after = {"COPP_GROUP|queue3_group1": eval(cap["CONFIG_DB COPP_GROUP|queue3_group1"][0]),
         "COPP_TRAP|dhcp_relay": eval(cap["CONFIG_DB COPP_TRAP|dhcp_relay"][0])}
# Before that deploy: the earlier l2d's trapping group and its dhcp,dhcpv6 row (the fixture's header).
before = {"COPP_GROUP|queue3_group1": dict(after["COPP_GROUP|queue3_group1"], trap_action="trap"),
          "COPP_TRAP|dhcp_relay": {"trap_group": "queue3_group1", "trap_ids": "dhcp,dhcpv6"}}

sw1 = Switch(before)
check("model: the earlier rows hold the group back (every trap in it disabled)",
      "queue3_group1" not in sw1.cm.appl and not sw1.cm.orch.traps.get("dhcp"), sw1.cm.appl)
# The deployed build's order: the group, then the trap, in one sync.
sw1.copp_group.set("queue3_group1", list(after["COPP_GROUP|queue3_group1"].items()))
sw1.copp.set("dhcp_relay", list(after["COPP_TRAP|dhcp_relay"].items()))
want_appl = eval(cap["APPL_DB COPP_TABLE:queue3_group1"][0])
check("model: the old order leaves APPL_DB as the switch had it", sw1.cm.appl.get("queue3_group1") == want_appl,
      sw1.cm.appl.get("queue3_group1"))
check("model: and orchagent refuses the trap, as the switch logged",
      sw1.cm.orch.failed == ["dhcp"] and any("Failed to create trap" in l for l in cap[[k for k in cap if k.startswith("syslog")][0]]),
      sw1.cm.orch.failed)

# The DX010 as it stands: the rows already ours, the trap not installed; this build starts.
del logs[:]
d = run(sw1)
check("restart on the refused state: the group goes whole, the trap is installed as a copy",
      sw1.cm.orch.traps.get("dhcp") == ("dui_dhcp", "copy") and
      sw1.cm.appl["dui_dhcp"].get("trap_action") == "copy" and
      "queue3_group1" not in sw1.cm.appl and "COPP_GROUP|queue3_group1" not in sw1.rows, (sw1.cm.orch.traps, sw1.cm.appl))
check("restart on the refused state: no new refusal", sw1.cm.orch.failed == ["dhcp"], sw1.cm.orch.failed)
check("restart on the refused state: seated once, said so", d.seats == 1 and
      any("installed as a copy" in m for m in logs), (d.seats, logs))
check("the image's group keeps its own traps", sw1.cm.orch.traps.get("lldp") == ("queue4_group3", "trap") and
      sw1.cm.orch.traps.get("udld") == ("queue4_group3", "trap"), sw1.cm.orch.traps)
n = len(sw1.cm.orch.failed), dict(sw1.rows)
run(sw1, 6)
check("a settled switch is left alone", (len(sw1.cm.orch.failed), sw1.rows) == n)

sw2 = Switch(before)
d = run(sw2)
check("from the earlier l2d's rows: the copy is installed first time",
      sw2.cm.orch.traps.get("dhcp") == ("dui_dhcp", "copy") and not sw2.cm.orch.failed and d.seats == 1,
      (sw2.cm.orch.traps, sw2.cm.orch.failed, d.seats))

sw3 = Switch({})
d = run(sw3)
check("from no rows: the copy is installed", sw3.cm.orch.traps.get("dhcp") == ("dui_dhcp", "copy") and
      not sw3.cm.orch.failed, (sw3.cm.orch.traps, sw3.cm.orch.failed))

now = {"COPP_GROUP|dui_dhcp": after["COPP_GROUP|queue3_group1"],
       "COPP_TRAP|dhcp_relay": dict(after["COPP_TRAP|dhcp_relay"], trap_group="dui_dhcp")}
sw4 = Switch(now)  # a reboot: coppmgr's start sends the group whole
check("model: after a reboot the rows install as they are", sw4.cm.orch.traps.get("dhcp") == ("dui_dhcp", "copy"),
      sw4.cm.orch.traps)
d = run(sw4)
check("after a reboot: read back, nothing seated", d.seats == 0 and d.verified, (d.seats, d.verified))

sw5 = Switch(before, refuse_copy=True)
del logs[:]
d = run(sw5, 30)
check("a SAI that refuses copy: seated twice, then said and left", d.seats == 2 and
      any("not counted" in m for m in logs) and not d.steps, (d.seats, logs))

sw6 = Switch(before, feature=True)  # a relaying VLAN: the image's trap is live in queue4_group3
d = run(sw6)
check("with the relay feature on: the copy is installed", sw6.cm.orch.traps.get("dhcp") == ("dui_dhcp", "copy"),
      sw6.cm.orch.traps)

# 202611: the earlier name is the image's group for LLDP and UDLD.
sw7 = Switch(after, cls=Coppmgr202611)
check("model: on 202611 the earlier l2d's saved row turns LLDP and UDLD into copies, as the VS had them",
      sw7.cm.orch.traps.get("lldp") == ("queue3_group1", "copy") and
      sw7.cm.orch.traps.get("udld") == ("queue3_group1", "copy"), sw7.cm.orch.traps)
trapped = {"lldp": ("queue3_group1", "trap"), "udld": ("queue3_group1", "trap"), "dhcp": ("dui_dhcp", "copy")}
d = run(sw7)
check("on 202611, from those rows: LLDP and UDLD trapped again, DHCP copied in the driver's group",
      sw7.cm.orch.traps == trapped and not sw7.cm.orch.failed and d.seats == 1,
      (sw7.cm.orch.traps, sw7.cm.orch.failed, d.seats))
for _ in range(4):
    d.configure(off)
    later()
check("on 202611, stopped: no row of ours left, the image's groups whole",
      not [k for k in sw7.rows if k.startswith("COPP_")] and sw7.cm.appl["queue3_group1"]["trap_action"] == "trap" and
      sw7.cm.orch.traps.get("lldp") == ("queue3_group1", "trap") and "dhcp" not in sw7.cm.orch.traps,
      (sw7.rows, sw7.cm.orch.traps))
sw8 = Switch({}, cls=Coppmgr202611)
run(sw8)
check("on 202611, from no rows: the same", sw8.cm.orch.traps == trapped, sw8.cm.orch.traps)
l2d.time.time = real_time
