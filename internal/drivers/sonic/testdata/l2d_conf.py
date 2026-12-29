# Runs disunified-l2d's pass (L2d.sync) over an l2.json that is missing, empty
# or cut short, with everything the pass calls replaced by a print:
#   UP / DOWN <why> / RELEASE <why>   spanning tree started, taken down, the
#                                     VLAN hold let go
#   PASS stp=<bool> dot1x=<bool>      the settings the detectors were given
#   TAKEN                             the config named as taken
#   QUIET                             the pass ended without touching anything
#   LOG <line> / STEP <name>
#
# usage: python3 l2d_conf.py <l2d.py> <tmpdir>
import importlib.util
import json
import os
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
pkg = types.ModuleType("swsscommon")
pkg.swsscommon = sw
sys.modules["swsscommon"], sys.modules["swsscommon.swsscommon"] = pkg, sw
spec = importlib.util.spec_from_file_location("l2d", sys.argv[1])
l2d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(l2d)

clock = [1000.0]
l2d.time = types.SimpleNamespace(time=lambda: clock[0], sleep=lambda s: None)
l2d.log = lambda msg, prio=None: print("LOG " + msg)
l2d.CONF = os.path.join(sys.argv[2], "l2.json")
l2d.CONF_TAKEN = os.path.join(sys.argv[2], "taken")
l2d.SYS = sys.argv[2]
GOOD = json.dumps({"stp": {"enabled": True}, "dot1x": {"ports": {"Ethernet120": "auto"}}})
passed = []


class Detector(object):
    def sync(self, conf):
        passed.append(1)
        print("PASS stp=%s dot1x=%s" % (conf["stp"]["enabled"], bool((conf.get("dot1x") or {}).get("ports"))))


def daemon():
    d = l2d.L2d()
    d.mstp = types.SimpleNamespace(running=lambda: True)
    d.dhcp = types.SimpleNamespace(configure=lambda c: None)
    d.detectors = [Detector()]
    d.db.hold_on = lambda: True
    d.adopt_check = False
    d.stp_up = lambda: print("UP") or True
    d.stp_down = lambda why: print("DOWN " + why)
    d.release_hold = lambda why: print("RELEASE " + why)
    d.take_conf = lambda digest: print("TAKEN")
    for n in ("sync_stp", "recoveries", "bpdu_tick", "publish", "guard_tick", "reassert", "leave_tick", "gateway_port"):
        setattr(d, n, lambda *a, **k: None)
    d.join_tick = lambda force=False: None
    return d


def put(body):
    if body is None:
        os.unlink(l2d.CONF)
        return
    with open(l2d.CONF, "w") as f:
        f.write(body)


def go(d):
    del passed[:]
    d.sync()
    if not passed:
        print("QUIET")


print("STEP good")
put(GOOD)
d = daemon()
go(d)
for name, body in (("missing", None), ("empty", ""), ("cut short", GOOD[:20]), ("a list", "[]")):
    print("STEP " + name)
    put(body)
    go(d)
    go(d)
print("STEP good again")
put(GOOD)
go(d)
print("STEP off")
put(json.dumps({"stp": {"enabled": False}}))
go(d)
print("STEP started without")
put("")
d = daemon()
go(d)
clock[0] += l2d.CONF_WAIT + 1
go(d)
put(GOOD)
go(d)
