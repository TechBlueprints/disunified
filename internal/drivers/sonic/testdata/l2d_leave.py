# Runs disunified-l2d's leave (docs/drivers/sonic.md 11.47) against two lab
# captures of the VS (contrib/sonic-image/vs-stp-hold/leave-capture.py): the
# switch before a leave and right after one. CONFIG_DB PORT, APPL_DB
# PORT_TABLE, COUNTERS_DB's port names and ASIC_DB's port admin states are
# the first capture's; the fake orchagent takes each APPL_DB admin_status
# write into ASIC_DB on its next poll (as the second capture shows it), and
# a port that goes admin down loses its oper status there. The clock is
# fake: a sleep only moves it.
#
# Each step is printed as "STEP <name>", then every write as
# "PUT <db> <table> <key> field=value ...", every log line as
# "LOG <prio> <msg>", "RESULT <what leave_ports returned>" and
# "MARK <ports in the marker, or none>".
#
# usage: python3 -I l2d_leave.py <l2d.py> <before> <after>
#        python3 -I l2d_leave.py <l2d.py> main-fail     (leave_main's exit status)
import fnmatch
import importlib.util
import json
import os
import sys
import tempfile
import types


class _Stub(object):
    def __init__(self, *args, **kwargs):
        if MODE == "main-fail":
            raise RuntimeError("database unix socket gone")

    def __getattr__(self, name):
        return lambda *args, **kwargs: None


MODE = sys.argv[2]
sw = types.ModuleType("swsscommon.swsscommon")
for name in ("DBConnector", "ProducerStateTable", "Table", "SubscriberStateTable", "Select"):
    setattr(sw, name, _Stub)
sw.FieldValuePairs = lambda pairs: pairs
pkg = types.ModuleType("swsscommon")
pkg.swsscommon = sw
sys.modules["swsscommon"], sys.modules["swsscommon.swsscommon"] = pkg, sw

spec = importlib.util.spec_from_file_location("l2d", sys.argv[1])
l2d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(l2d)

PRIO = {l2d.syslog.LOG_ERR: "ERR", l2d.syslog.LOG_WARNING: "WARNING", l2d.syslog.LOG_INFO: "INFO"}
l2d.log = lambda msg, prio=l2d.syslog.LOG_INFO: print("LOG %s %s" % (PRIO.get(prio, prio), msg), flush=True)
l2d.LEAVE_MARK = os.path.join(tempfile.mkdtemp(), "leave")
l2d.LEAVE_UNIT = l2d.LEAVE_MARK + ".service"  # installed: the daemon starts it after a swss restart
open(l2d.LEAVE_UNIT, "w").close()

if MODE == "main-fail":
    # --leave with the databases unreachable: logged, exit status 0
    l2d.syncd_id = lambda: "101:5000"
    l2d.leave_main("reboot")
    sys.exit(3)  # not reached: leave_main ends the process


def sections(path):
    out, name = {}, None
    for line in open(path):
        if line.startswith("@@@ "):
            name = line[4:].strip()
            out[name] = ""
        elif name:
            out[name] += line
    return {k: json.loads(v) for k, v in out.items() if k != "end"}


BEFORE, AFTER = sections(sys.argv[2]), sections(sys.argv[3])
SEP = {"APPL_DB": ":", "CONFIG_DB": "|", "STATE_DB": "|"}


class Clock(object):
    def __init__(self):
        self.now = 1764800000.0
        self.orch = None

    def time(self):
        return self.now

    def sleep(self, s):
        self.now += s
        if self.orch:
            self.orch()


clock = Clock()
l2d.time = clock
dbs = {}
stuck = set()  # ports the fake orchagent never takes down
writes = []


def load():
    dbs.clear()
    dbs["CONFIG_DB"] = {k: dict(v) for k, v in BEFORE["cfg_port"].items()}
    dbs["APPL_DB"] = {k: dict(v) for k, v in BEFORE["appl_port"].items()}
    dbs["COUNTERS_DB"] = {k: dict(v) for k, v in BEFORE["counters_map"].items()}
    dbs["ASIC_DB"] = {k: dict(v) for k, v in BEFORE["asic_port"].items()}
    dbs["STATE_DB"] = {k: dict(v) for k, v in BEFORE["state_restart"].items()}
    del writes[:]
    stuck.clear()


class T(object):
    def __init__(self, db, table):
        self.db, self.table = db, table

    def set(self, k, pairs):
        print("PUT %s %s %s %s" % (self.db, self.table, k, " ".join("%s=%s" % kv for kv in pairs)))
        dbs[self.db].setdefault(self.table + SEP[self.db] + k, {}).update(dict(pairs))
        writes.append(k)


def orchagent():
    """Each APPL_DB admin state into ASIC_DB: the port's oid from
    COUNTERS_PORT_NAME_MAP, the value as the after-capture's form ("true" /
    "false"); admin down takes oper down with it."""
    oids = dbs["COUNTERS_DB"]["COUNTERS_PORT_NAME_MAP"]
    for k, row in dbs["APPL_DB"].items():
        p = k.split(":", 1)[1]
        if p in stuck or p not in oids or "admin_status" not in row:
            continue
        key = "ASIC_STATE:SAI_OBJECT_TYPE_PORT:" + oids[p]
        dbs["ASIC_DB"].setdefault(key, {})["SAI_PORT_ATTR_ADMIN_STATE"] = "true" if row["admin_status"] == "up" else "false"
        if row["admin_status"] == "down":
            row["oper_status"] = "down"


clock.orch = orchagent


class FakeDB(object):
    appl, cfg, state, asic, counters = "APPL_DB", "CONFIG_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB"

    def __init__(self):
        self.ifport_pst = T("APPL_DB", "PORT_TABLE")

    @staticmethod
    def keys(conn, pattern):
        return sorted(k for k in dbs.get(conn, {}) if fnmatch.fnmatchcase(k, pattern))

    @staticmethod
    def hgetall(conn, key):
        return dict(dbs.get(conn, {}).get(key, {}))

    def lag_members(self, lag):
        return []


l2d.put = lambda table, key, pairs: table.set(key, pairs)
l2d.run = lambda args, check=False, stdin=None: print("RUN " + " ".join(args))
CHIP = ["101:5000"]
l2d.syncd_id = lambda: CHIP[0]


def step(name):
    print("STEP " + name)


def mark():
    m = l2d.read_mark()
    print("MARK " + ("none" if m is None else ",".join(m.get("ports") or []) or "empty"))


def daemon(blocked=()):
    d = l2d.L2d.__new__(l2d.L2d)
    d.db = FakeDB()
    d.blocked = {p: clock.now + 100 for p in blocked}
    d.bpdu_held = {}
    d.join = None  # no join hold (11.48)
    d.conf = {"stp": {"enabled": False}}  # the join's steps turn it on
    return d


# The after-capture is what the fake orchagent must reach: the same oids,
# every front-panel port's admin state false (the CPU port has none).
# Checked here so a recapture that disagrees fails.
FRONT = set(BEFORE["counters_map"]["COUNTERS_PORT_NAME_MAP"].values())
for k, row in AFTER["asic_port"].items():
    if k.rsplit(":", 2)[-2] + ":" + k.rsplit(":", 1)[-1] in FRONT and row.get("SAI_PORT_ATTR_ADMIN_STATE") != "false":
        print("AFTER-NOT-DOWN " + k)

load()
step("leave")
print("RESULT " + l2d.leave_ports(FakeDB(), "reboot"))
mark()
for k, row in sorted(dbs["ASIC_DB"].items()):
    if k.split("PORT:", 1)[1] in FRONT and row.get("SAI_PORT_ATTR_ADMIN_STATE") != "false":
        print("ASIC-UP " + k)

load()
stuck.add("Ethernet8")
step("stuck")
t0 = clock.now
print("RESULT " + l2d.leave_ports(FakeDB(), "stop"))
print("TOOK %.1f" % (clock.now - t0))
mark()

load()
step("nosyncd")
CHIP[0] = ""
print("RESULT " + l2d.leave_ports(FakeDB(), "stop"))
CHIP[0] = "101:5000"

load()
step("warm")
dbs["STATE_DB"]["WARM_RESTART_ENABLE_TABLE|system"] = {"enable": "true"}
print("RESULT " + l2d.leave_ports(FakeDB(), "stop"))

load()
step("fast")
dbs["STATE_DB"]["FAST_RESTART_ENABLE_TABLE|system"] = {"enable": "true"}
print("RESULT " + l2d.leave_ports(FakeDB(), "stop"))

# The daemon over a leave whose stop has not come (yet).
load()
l2d.drop_mark()
step("setup-daemon")
l2d.leave_ports(FakeDB(), "reboot")
step("tick-leaving")  # portmgrd copied CONFIG_DB's admin state up after a write of the row
dbs["APPL_DB"]["PORT_TABLE:Ethernet0"]["admin_status"] = "up"
daemon().leave_tick()
mark()

step("restore-leaving")  # a hold released while leaving: the port stays down
daemon().restore("Ethernet4")

step("tick-nosyncd")  # the stop under way: syncd gone
CHIP[0] = ""
clock.now += l2d.LEAVE_STALE + 5
daemon().leave_tick()
mark()

step("tick-stale")  # syncd still the leave's after LEAVE_STALE: no reboot came
CHIP[0] = "101:5000"
dbs["CONFIG_DB"]["PORT|Ethernet12"]["admin_status"] = "down"  # the operator's admin down
daemon(blocked=["Ethernet8"]).leave_tick()
mark()

load()
step("setup-newsyncd")
l2d.leave_ports(FakeDB(), "stop")
step("tick-newsyncd-noinit")  # another syncd, APPL_DB not rebuilt yet
CHIP[0] = "202:7000"
init = dbs["APPL_DB"].pop("PORT_TABLE:PortInitDone")
daemon().leave_tick()
mark()

step("tick-newsyncd")
dbs["APPL_DB"]["PORT_TABLE:PortInitDone"] = init
daemon().leave_tick()
mark()
CHIP[0] = "101:5000"

load()
step("setup-rejoin")
l2d.leave_ports(FakeDB(), "reboot")
step("rejoin")  # --rejoin by hand, with a BPDU guard hold
d = daemon()
d.bpdu_held = {"Ethernet20": "2026-12-04T00:00:00Z"}
l2d.rejoin(d.db, d.holding(), "by hand")
mark()
