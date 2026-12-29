# Runs disunified-l2d's 802.1X hold VLAN and RADIUS-assigned VLANs (Dot1xGuard,
# docs/drivers/sonic.md 11.26.15-17) against fakes: Redis tables in dicts, the
# kernel bridge's VLAN table, ebtables (l2d_ebtables.py), and orchagent's
# VLAN-member rules as portsorch applies them (read in sonic-swss 202511's
# portsorch.cpp and seen on the lab VS, dot1x-vlan-move-20261201.txt): an
# untagged member sets the port's PVID, its removal resets it to 1, and a port
# left in no VLAN loses its bridge port. The RADIUS answers are the ones
# hostapd's integrated server sent on the VS (dot1x-radius-vlan-20261201.txt),
# each with the request authenticator and identifier it answered, which this l2d
# is made to use. Prints one line per effect:
#   PST <table> <key> f=v ... / PSTDEL <table> <key>    APPL_DB writes
#   ASIC <port> pvid=<n> members=<placement> bp=<n>     the chip after each one
#   OPEN <port> <vlan>   the port became a member of a real VLAN no admitted
#                        host of it is placed in (never expected)
#   KERNEL <port> add|del <vid> [untagged]
#   SET/DEL/HDEL STATE_DB rows, EB ebtables-restore lines, LOG, STEP, STATE
#   CHIP <when> l2d=<what the release gate's chip check misses for the port>
#        cfg=<what it would miss held to CONFIG_DB alone> (docs/drivers/sonic.md
#        11.46: a placed port is held to what orchagent was asked for it)
#
# The Credentials steps take hostapd's station replies captured on the VS's
# spike (dot1x-hostapd-vlan-20261201.txt's "@@@ sta" sections).
#
# usage: python3 l2d_dot1x_hold.py <l2d.py> <dot1x-radius-vlan-20261201.txt> <dot1x-hostapd-vlan-20261201.txt>
import fnmatch
import importlib.util
import json
import os
import re
import shutil
import socket as realsocket
import struct
import sys
import tempfile
import types

STORE = {"CONFIG_DB": {}, "APPL_DB": {}, "STATE_DB": {}, "ASIC_DB": {}, "COUNTERS_DB": {}}
PORT, HOLD, ANCHOR, NATIVE = "Ethernet8", 4093, 4092, 4094
SECRET = "dui-test-secret"  # the VS run's test secret
SWITCH = "02:00:00:00:00:01"


class Conn(object):
    def __init__(self, name, *args):
        self.name = name
        STORE.setdefault(name, {})

    def keys(self, pattern):
        return sorted(k for k in STORE[self.name] if fnmatch.fnmatchcase(k, pattern))

    def hgetall(self, key):
        return dict(STORE[self.name].get(key, {}))


def sep(conn):
    return ":" if conn.name in ("APPL_DB", "ASIC_DB", "COUNTERS_DB") else "|"


# --- the chip: portsorch's VLAN-member rules ----------------------------------------

CHIP = {"members": {}, "pvid": 1, "bp": 1}  # PORT's, as ASIC_DB holds them
ADMITTED_VLANS = set()  # the VLANs an admitted host of PORT is placed in (the test keeps it)


def chip_show():
    mem = ",".join("%d%s" % (v, "t" if t else "u") for v, t in sorted(CHIP["members"].items())) or "-"
    print("ASIC %s pvid=%d members=%s bp=%d" % (PORT, CHIP["pvid"], mem, CHIP["bp"]))
    for v in CHIP["members"]:
        if v not in (HOLD, ANCHOR) and v not in ADMITTED_VLANS:
            print("OPEN %s %d" % (PORT, v))
    asic_write()


def asic_write():
    """ASIC_DB as l2d reads it: the port, its bridge port, the VLANs, the members."""
    a = STORE["ASIC_DB"]
    for k in [k for k in a if k.startswith("ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:") or k.startswith("ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:")]:
        del a[k]
    a["ASIC_STATE:SAI_OBJECT_TYPE_PORT:oid:0x1000000000008"] = {"SAI_PORT_ATTR_PORT_VLAN_ID": str(CHIP["pvid"])}
    for v in (200, ANCHOR, HOLD, NATIVE):
        a["ASIC_STATE:SAI_OBJECT_TYPE_VLAN:oid:0x26%012d" % v] = {"SAI_VLAN_ATTR_VLAN_ID": str(v)}
    bp = "oid:0x3a00000000%04d" % CHIP["bp"]
    a["ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:" + bp] = {"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_PORT",
                                                        "SAI_BRIDGE_PORT_ATTR_PORT_ID": "oid:0x1000000000008"}
    for v, t in CHIP["members"].items():
        a["ASIC_STATE:SAI_OBJECT_TYPE_VLAN_MEMBER:oid:0x27%012d" % v] = {
            "SAI_VLAN_MEMBER_ATTR_VLAN_ID": "oid:0x26%012d" % v, "SAI_VLAN_MEMBER_ATTR_BRIDGE_PORT_ID": bp,
            "SAI_VLAN_MEMBER_ATTR_VLAN_TAGGING_MODE": "SAI_VLAN_TAGGING_MODE_" + ("TAGGED" if t else "UNTAGGED")}


def chip_member(vid, tagging, add):
    if add:
        if vid in CHIP["members"]:
            return  # portsorch: a duplicate entry is dropped as it is
        CHIP["members"][vid] = tagging != "untagged"
        if tagging == "untagged":
            CHIP["pvid"] = vid
    else:
        if vid not in CHIP["members"]:
            return
        if not CHIP["members"].pop(vid):
            CHIP["pvid"] = 1
        if not CHIP["members"]:
            CHIP["bp"] += 1  # removeBridgePort, and a new one at the next add
            print("BRIDGE_PORT_REMOVED %s" % PORT)
    chip_show()


class PST(object):
    def __init__(self, conn, table):
        self.conn, self.table = conn, table

    def set(self, key, pairs):
        print("PST %s %s %s" % (self.table, key, " ".join("%s=%s" % p for p in pairs)))
        STORE[self.conn.name].setdefault(self.table + ":" + key, {}).update(dict(pairs))
        if self.table == "VLAN_MEMBER_TABLE" and key.endswith(":" + PORT):
            ORCH.append((int(key.split(":")[0][4:]), dict(pairs).get("tagging_mode", "untagged"), True))

    def _del(self, key):
        print("PSTDEL %s %s" % (self.table, key))
        STORE[self.conn.name].pop(self.table + ":" + key, None)
        if self.table == "VLAN_MEMBER_TABLE" and key.endswith(":" + PORT):
            ORCH.append((int(key.split(":")[0][4:]), "", False))


ORCH = []  # APPL_DB VLAN member writes orchagent has not taken yet


def orch():
    """orchagent takes what is queued: the chip follows only now."""
    while ORCH:
        chip_member(*ORCH.pop(0))


class Table(object):
    def __init__(self, conn, table):
        self.conn, self.table = conn, table

    def full(self, key):
        return self.table + sep(self.conn) + key

    def set(self, key, pairs):
        print("SET %s %s" % (self.full(key), " ".join("%s=%s" % p for p in pairs)))
        STORE[self.conn.name].setdefault(self.full(key), {}).update(dict(pairs))

    def hdel(self, key, field):
        print("HDEL %s %s" % (self.full(key), field))
        STORE[self.conn.name].get(self.full(key), {}).pop(field, None)

    def _del(self, key):
        if self.full(key) in STORE[self.conn.name]:
            print("DEL %s" % self.full(key))
        STORE[self.conn.name].pop(self.full(key), None)


class _Stub(object):
    def __init__(self, *args, **kwargs):
        pass

    def __getattr__(self, name):
        return lambda *args, **kwargs: None


class Flusher(object):
    def __init__(self, conn, channel):
        self.channel = channel

    def send(self, op, data, values):
        print("FLUSH %s %s %s" % (self.channel, op, data))


sw = types.ModuleType("swsscommon.swsscommon")
sw.DBConnector, sw.ProducerStateTable, sw.Table = Conn, PST, Table
sw.SubscriberStateTable = sw.Select = _Stub
sw.NotificationProducer = Flusher
sw.FieldValuePairs = lambda pairs: pairs
pkg = types.ModuleType("swsscommon")
pkg.swsscommon = sw
sys.modules["swsscommon"], sys.modules["swsscommon.swsscommon"] = pkg, sw

spec = importlib.util.spec_from_file_location("l2d", sys.argv[1])
l2d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(l2d)
ebspec = importlib.util.spec_from_file_location("l2d_ebtables", os.path.join(os.path.dirname(os.path.abspath(__file__)), "l2d_ebtables.py"))
ebmod = importlib.util.module_from_spec(ebspec)
ebspec.loader.exec_module(ebmod)

# --- the capture ------------------------------------------------------------------

EXCH = re.compile(r"^EXCH (\d+) (\S+) id=(\d+) auth=([0-9a-f-]+) (accept|reject) ([0-9a-f]+)$")
ex = {}
for line in open(sys.argv[2]):
    m = EXCH.match(line.strip())
    if m:
        ex[int(m.group(1))] = {"mac": m.group(2), "id": int(m.group(3)), "auth": bytes.fromhex(m.group(4).replace("-", "")),
                               "result": m.group(5), "answer": bytes.fromhex(m.group(6))}

STA = {}
cur = None
for line in open(sys.argv[3]):
    line = line.rstrip("\n")
    if line.startswith("@@@ sta "):
        cur = line[8:]
        STA[cur] = ""
    elif line == "@@@ end":
        cur = None
    elif cur is not None:
        STA[cur] += line + "\n"

# --- fakes ------------------------------------------------------------------------

TMP = tempfile.mkdtemp(prefix="duihold", dir="/tmp")
CHAINS = {"INPUT": [], "FORWARD": [], "OUTPUT": []}
EB = ebmod.Filter(CHAINS)


class Done(object):
    def __init__(self, out="", rc=0):
        self.stdout, self.stderr, self.returncode = out, "", rc


def run(args, check=False, stdin=None):
    print("RUN " + " ".join(args))
    if args[0] == l2d.EBTABLES_RESTORE:
        lines, rc = EB.restore(stdin)
        for l in lines:
            print("EB " + l)
        return Done("", rc)
    if args[0] == l2d.EBTABLES:
        out, rc = EB.ebtables(args[1:])
        return Done(out, rc)
    return Done()


KERNEL = {}  # ifindex -> {vid: tagged}


def kernel_vlans():
    return {i: dict(v) for i, v in KERNEL.items()}


def kernel_vlan(port, vid, untagged, add):
    idx = int(open("%s/sys/%s/ifindex" % (TMP, port)).read())
    vl = KERNEL.setdefault(idx, {})
    if add:
        vl[vid] = not untagged
    else:
        vl.pop(vid, None)
    print("KERNEL %s %s %d%s" % (port, "add" if add else "del", vid, " untagged" if untagged else ""))
    return True


class Queue(object):
    fdno = 1000

    def __init__(self):
        Queue.fdno += 1
        self.fd, self.q, self.sent = Queue.fdno, [], []

    def fileno(self):
        return self.fd

    def setblocking(self, flag):
        pass

    def bind(self, addr):
        pass

    def close(self):
        pass

    def recvfrom(self, n):
        if not self.q:
            raise BlockingIOError()
        return self.q.pop(0)

    def sendto(self, data, addr):
        self.sent.append((data, addr))


SOCKS = {}


def fake_socket(family, kind, proto=0):
    s = Queue()
    SOCKS.setdefault(family, []).append(s)
    return s


fake = types.SimpleNamespace(AF_PACKET=17, AF_INET=realsocket.AF_INET, AF_INET6=realsocket.AF_INET6,
                             AF_UNIX=realsocket.AF_UNIX, SOCK_RAW=realsocket.SOCK_RAW,
                             SOCK_DGRAM=realsocket.SOCK_DGRAM, htons=realsocket.htons,
                             inet_aton=realsocket.inet_aton, socket=fake_socket)


class Clock(object):
    now = 1000.0

    def time(self):
        return Clock.now

    def sleep(self, s):
        Clock.now += s
        orch()

    def __getattr__(self, name):
        import time
        return getattr(time, name)


NEXT_AUTH = []
real_urandom = os.urandom
EB.watch(l2d.Dot1xGuard, "dot1x")
l2d.run = run
l2d.log = lambda msg, prio=None: print("LOG " + msg)
l2d.socket = fake
l2d.time = Clock()
l2d.os.urandom = lambda n: NEXT_AUTH.pop(0) if n == 16 and NEXT_AUTH else real_urandom(n)
l2d.kernel_vlans = kernel_vlans
l2d.kernel_vlan = kernel_vlan
l2d.SYS = TMP + "/sys"
l2d.PROC = TMP + "/proc"
l2d.DOT1X_RUN = TMP + "/run"
l2d.DOT1X_SECRET = TMP + "/secret"
l2d.HOSTAPD = TMP + "/no-hostapd"
l2d.HOSTAPD_VLAN = TMP + "/hostapd.vlan"
os.makedirs(TMP + "/sys/" + PORT, exist_ok=True)
os.makedirs(TMP + "/proc", exist_ok=True)
for f, v in (("carrier", "1"), ("ifindex", "8")):
    with open("%s/sys/%s/%s" % (TMP, PORT, f), "w") as fh:
        fh.write(v + "\n")
with open(l2d.DOT1X_SECRET, "w") as f:
    f.write(SECRET + "\n")


def reset_switch():
    """The switch as the driver leaves it with 802.1X on (11.26.15): the port an
    untagged member of the hold VLAN alone in CONFIG_DB, APPL_DB, the chip and
    the kernel, closed by learn_mode drop."""
    STORE["CONFIG_DB"].clear()
    STORE["CONFIG_DB"].update({
        "DEVICE_METADATA|localhost": {"mac": SWITCH},
        "PORT|" + PORT: {"admin_status": "up", "learn_mode": "drop"},
        "VLAN|Vlan200": {"vlanid": "200"}, "VLAN|Vlan4092": {"vlanid": "4092"},
        "VLAN|Vlan4093": {"vlanid": "4093"}, "VLAN|Vlan4094": {"vlanid": "4094"},
        "VLAN_MEMBER|Vlan4093|" + PORT: {"tagging_mode": "untagged"},
    })
    for k in [k for k in STORE["APPL_DB"] if k.startswith("VLAN_MEMBER_TABLE:") or k.startswith("FDB_TABLE:")]:
        del STORE["APPL_DB"][k]
    STORE["APPL_DB"]["PORT_TABLE:" + PORT] = {"admin_status": "up", "learn_mode": "drop"}
    STORE["APPL_DB"]["VLAN_MEMBER_TABLE:Vlan4093:" + PORT] = {"tagging_mode": "untagged"}
    STORE["STATE_DB"]["PORT_TABLE|" + PORT] = {"state": "ok"}
    STORE["COUNTERS_DB"]["COUNTERS_PORT_NAME_MAP"] = {PORT: "oid:0x1000000000008"}
    CHIP["members"], CHIP["pvid"] = {HOLD: False}, HOLD
    del ORCH[:]
    KERNEL.clear()
    KERNEL[8] = {HOLD: False}
    asic_write()


def conf(dyn=True, hold=True):
    d = {"servers": [{"ip": "127.0.0.1", "port": 18120}], "nas_ip": "127.0.0.1",
         "ports": {PORT: "mac_based"}, "idle_timeout": {PORT: 40}}
    if hold:
        d.update({"hold_vlan": HOLD, "anchor_vlan": ANCHOR, "native_vlan": NATIVE, "dynvlan": dyn,
                  "vlans": {PORT: {"untagged": NATIVE}}})
    return {"dot1x": d}


class L2(object):
    def __init__(self):
        self.db = l2d.DB()
        self.stp_on = True
        self.mapped = {200, ANCHOR, HOLD, NATIVE}


def step(n):
    print("STEP " + n)


def state(what, value):
    print("STATE %s %s" % (what, json.dumps(value, sort_keys=True)))


def frame(src):
    s = bytes(int(x, 16) for x in src.split(":"))
    return b"\xff" * 6 + s + b"\x08\x06" + b"\0" * 46


def chip(g, when):
    """The release gate's chip check for the port (11.46), as l2d makes it and
    as CONFIG_DB alone would have it."""
    c = l2d.Chip(g.db)
    held = l2d.L2d.port_missing(types.SimpleNamespace(dot1x=g), c, PORT)
    print("CHIP %s l2d=%s cfg=%s" % (when, ";".join(held) or "complete",
                                     ";".join(c.missing(PORT)) or "complete"))


def exchange(g, n, mid=None):
    """Host n's frame, l2d's request (with the capture's identifier and
    authenticator), and the server's captured answer; `mid` runs once the
    answer is taken, before orchagent and the main loop move the port."""
    e = ex[n]
    g.next_id = e["id"]
    NEXT_AUTH.append(e["auth"])
    pkt = [s for s in SOCKS[fake.AF_PACKET] if s in g.mab_socks.values()][0]
    pkt.q.append((frame(e["mac"]), (PORT, 0x0003, 0, 1, b"")))
    g.readable(pkt.fileno())
    radius = SOCKS[realsocket.AF_INET][-1]
    sent = radius.sent[:]
    del radius.sent[:]
    state("request id", [p[1] for p, _ in sent])
    radius.q.append((e["answer"], ("127.0.0.1", 18120)))
    g.readable(radius.fileno())
    if mid:
        g.tick()  # the move's first step: under way, not finished
        mid()
    settle(g)


def settle(g):
    """orchagent and l2d's main loop take turns until the moves are done."""
    for _ in range(10):
        orch()
        g.tick()


def counters(n):
    STORE["COUNTERS_DB"]["COUNTERS:oid:0x1000000000008"] = {
        "SAI_PORT_STAT_IF_IN_UCAST_PKTS": str(n), "SAI_PORT_STAT_IF_IN_NON_UCAST_PKTS": "7"}


def show(g):
    state("row", {k: v for k, v in STORE["STATE_DB"].get(l2d.DOT1X_TABLE + "|" + PORT, {}).items() if k != "mab_heard"})
    state("chain", CHAINS.get(l2d.DOT1X_CHAIN))
    state("fdb", sorted(k for k in STORE["APPL_DB"] if k.startswith("FDB_TABLE:")))
    state("appl", sorted(k for k in STORE["APPL_DB"] if k.startswith("VLAN_MEMBER_TABLE:")))
    state("kernel", sorted(KERNEL.get(8, {}).items()))
    state("cfg", sorted(k for k in STORE["CONFIG_DB"] if k.startswith("VLAN_MEMBER|")))


reset_switch()
g = l2d.Dot1xGuard(L2())

step("start")
g.sync(conf())
settle(g)
show(g)
chip(g, "held")

step("accept vlan 200")
ADMITTED_VLANS.update({200})
exchange(g, 2, mid=lambda: chip(g, "moving"))
show(g)
chip(g, "placed")

step("a second host whose accept differs")
exchange(g, 3)
show(g)

step("idle, passing traffic")
counters(100)
g.sync(conf())
for i in range(1, 7):  # 60 s of traffic the CPU never sees, read every 10 s
    Clock.now += 10
    counters(100 + 50 * i)
    g.sync(conf())
    settle(g)
settle(g)
show(g)

step("idle, silent")
Clock.now += 45
g.sync(conf())
settle(g)
ADMITTED_VLANS.clear()
show(g)
chip(g, "back")

step("accept naming a name")
Clock.now += 61
exchange(g, 4)
show(g)

step("accept vlan 200, tag 1")
ADMITTED_VLANS.update({200})
exchange(g, 5)
show(g)

step("restart")
g2 = l2d.Dot1xGuard(g.l2d)
g2.sync(conf())
settle(g2)
show(g2)

step("interrupted move")
CHIP["members"][ANCHOR] = True
STORE["APPL_DB"]["VLAN_MEMBER_TABLE:Vlan4092:" + PORT] = {"tagging_mode": "tagged"}
asic_write()
ADMITTED_VLANS.clear()
g3 = l2d.Dot1xGuard(g.l2d)
g3.sync(conf())
settle(g3)
show(g3)

step("reject")
Clock.now += 61
exchange(g3, 6)
show(g3)

step("accept vlan 1")
ADMITTED_VLANS.update({NATIVE})
exchange(g3, 7)
show(g3)

step("swss restart")
reset_switch()
g3.swss_restarted()
g3.sync(conf())
settle(g3)
show(g3)

step("teardown")
g3.teardown()
ADMITTED_VLANS.clear()
show(g3)

step("teardown, a fresh process")
# as `disunified-l2d --teardown` runs it: a new daemon over an earlier one's
# cpu_trap port (the DX010's run of 2026-12-02 left it trapped)
STORE["APPL_DB"]["PORT_TABLE:" + PORT]["learn_mode"] = "cpu_trap"
STORE["STATE_DB"][l2d.DOT1X_TABLE + "|" + PORT] = {"mode": "mac_based", "authorized": "", "failures": "0"}
gt = l2d.Dot1xGuard(g.l2d)
gt.teardown()
state("learn", STORE["APPL_DB"]["PORT_TABLE:" + PORT].get("learn_mode"))
state("rows", sorted(k for k in STORE["STATE_DB"] if k.startswith(l2d.DOT1X_TABLE)))

step("dynvlan off")
reset_switch()
Clock.now += 100
g4 = l2d.Dot1xGuard(g.l2d)
g4.sync(conf(dyn=False))
settle(g4)
ADMITTED_VLANS.update({NATIVE})
exchange(g4, 2)
show(g4)

step("no hold vlan")
for k in [k for k in STORE["STATE_DB"] if k.startswith(l2d.DOT1X_TABLE)]:
    del STORE["STATE_DB"][k]
reset_switch()
CHIP["members"], CHIP["pvid"] = {NATIVE: False}, NATIVE
STORE["CONFIG_DB"]["VLAN_MEMBER|Vlan4094|" + PORT] = {"tagging_mode": "untagged"}
del STORE["CONFIG_DB"]["VLAN_MEMBER|Vlan4093|" + PORT]
ADMITTED_VLANS.update({NATIVE})
g5 = l2d.Dot1xGuard(g.l2d)
g5.sync(conf(hold=False))
settle(g5)
Clock.now += 100
exchange(g5, 2)
show(g5)

# --- Credentials (auto) with hostapd's vlan_id --------------------------------------


def creds_conf(dyn=True):
    c = conf(dyn=dyn)
    c["dot1x"]["ports"] = {PORT: "auto"}
    c["dot1x"].pop("idle_timeout")
    return c


def connected(g, user):
    """hostapd authorised the supplicant: its event, then its STA reply as captured."""
    sent = []
    g.ctrl = lambda port, cmd: (sent.append(cmd), STA[user] if cmd.startswith("STA ") else "OK\n")[1]
    g.event(PORT, "<3>AP-STA-CONNECTED 02:00:00:00:0b:10")
    settle(g)
    state("ctrl", sent)


step("credentials conf")
for k in [k for k in STORE["STATE_DB"] if k.startswith(l2d.DOT1X_TABLE)]:
    del STORE["STATE_DB"][k]
reset_switch()
with open(l2d.HOSTAPD_VLAN, "w") as f:
    f.write("dynamic_vlan\n")
g6 = l2d.Dot1xGuard(g.l2d)
g6.sync(creds_conf())
settle(g6)
state("hostapd conf", [l for l in g6.hostapd_conf(PORT).split("\n") if "vlan" in l])
state("vlan file", g6.vlan_file())

step("credentials vlan 200")
ADMITTED_VLANS.clear()
ADMITTED_VLANS.update({200})
connected(g6, "work")
show(g6)
state("learn", STORE["APPL_DB"]["PORT_TABLE:" + PORT].get("learn_mode"))

step("credentials logoff")
g6.event(PORT, "<3>AP-STA-DISCONNECTED 02:00:00:00:0b:10")
settle(g6)
ADMITTED_VLANS.clear()
show(g6)
state("learn", STORE["APPL_DB"]["PORT_TABLE:" + PORT].get("learn_mode"))

step("credentials no vlan")
ADMITTED_VLANS.update({NATIVE})
connected(g6, "home")
show(g6)
g6.event(PORT, "<3>AP-STA-DISCONNECTED 02:00:00:00:0b:10")
settle(g6)
ADMITTED_VLANS.clear()

step("credentials, no answer about the vlan")
for answer in ("", "FAIL\n"):
    STA["silent"] = answer
    connected(g6, "silent")
    show(g6)

step("credentials, hostapd without vlan parsing")
os.unlink(l2d.HOSTAPD_VLAN)
connected(g6, "work")
show(g6)
state("hostapd conf", [l for l in g6.hostapd_conf(PORT).split("\n") if "vlan" in l])

# --- a host swapped on a port whose link stays up ------------------------------------
# A (accept: VLAN 200) admitted, then gone; B (accept: no VLAN) sending on the
# same port, refused while A holds VLAN 200, its frames counted by the port.

step("swap")
for k in [k for k in STORE["STATE_DB"] if k.startswith(l2d.DOT1X_TABLE)]:
    del STORE["STATE_DB"][k]
reset_switch()
Clock.now += 1000
g7 = l2d.Dot1xGuard(g.l2d)
g7.sync(conf())
settle(g7)
ADMITTED_VLANS.clear()
ADMITTED_VLANS.update({200})
exchange(g7, 11)  # A: 02:00:00:00:0a:01, VLAN 200
state("admitted at", Clock.now)
answers = [3, 9]  # B's two accepts (no VLAN), as the VS's server sent them
counters(1000)
g7.sync(conf())
for i in range(1, 11):  # 100 s: B sends every 10 s, A is silent, the port counts B's frames
    Clock.now += 10
    counters(1000 + 50 * i)
    e = ex[answers[0]] if answers else None
    if e:
        g7.next_id = e["id"]
        NEXT_AUTH[:] = [e["auth"]]
    pkt = [x for x in SOCKS[fake.AF_PACKET] if x in g7.mab_socks.values()][0]
    pkt.q.append((frame("02:00:00:00:0a:02"), (PORT, 0x0003, 0, 1, b"")))
    g7.readable(pkt.fileno())
    radius = SOCKS[realsocket.AF_INET][-1]
    if radius.sent and e:
        del radius.sent[:]
        answers.pop(0)
        radius.q.append((e["answer"], ("127.0.0.1", 18120)))
        g7.readable(radius.fileno())
    del NEXT_AUTH[:]
    g7.sync(conf())
    settle(g7)  # (A's way out of VLAN 200, if it went, is checked against A's VLAN)
    if not STORE["STATE_DB"].get(l2d.DOT1X_TABLE + "|" + PORT, {}).get("authorized"):
        ADMITTED_VLANS.clear()
        ADMITTED_VLANS.update({NATIVE})
    state("at", [i * 10, STORE["STATE_DB"].get(l2d.DOT1X_TABLE + "|" + PORT, {}).get("authorized", ""),
                 STORE["STATE_DB"].get(l2d.DOT1X_TABLE + "|" + PORT, {}).get("failures", "")])
show(g7)

# While spanning tree waits at the release gate (11.46: stp_on False, the
# gate set), a move's first step still waits for its VLANs to be in their own
# instance (11.44): VLAN 200 is not mapped yet, so the anchor goes nowhere.
step("move during the gate")
reset_switch()
for k in [k for k in STORE["STATE_DB"] if k.startswith(l2d.DOT1X_TABLE + "|")]:
    del STORE["STATE_DB"][k]  # no host kept from the runs above
gate_l2 = L2()
gate_l2.stp_on, gate_l2.gate, gate_l2.mapped = False, {}, {ANCHOR, HOLD, NATIVE}
g8 = l2d.Dot1xGuard(gate_l2)
g8.sync(conf())
settle(g8)
g8.moves[PORT] = {"target": frozenset({(200, False)}), "step": 0, "until": Clock.now + 60, "from": g8.appl_place(PORT)}
g8.move_step(PORT)
state("gate move", [g8.moves[PORT]["step"], "Vlan%d:%s" % (ANCHOR, PORT) in
                    " ".join(k for k in STORE["APPL_DB"] if k.startswith("VLAN_MEMBER_TABLE:"))])
gate_l2.mapped.add(200)
g8.move_step(PORT)
state("gate move mapped", [g8.moves.get(PORT, {}).get("step"), any(
    k == "VLAN_MEMBER_TABLE:Vlan%d:%s" % (ANCHOR, PORT) for k in STORE["APPL_DB"])])
shutil.rmtree(TMP, ignore_errors=True)
