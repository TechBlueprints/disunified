#!/usr/bin/env python3
# The candidate 802.1X guard of branch claude/dot1x-radius-vlan-a7ef10, run by hand on one port beside the
# installed disunified-l2d (docs/drivers/sonic.md 11.26.15-16 hand test). Its own run directory and secret,
# no authenticator (MAC Address only), no EAPOL trap (the installed l2d would remove it each pass; ARP's
# trap brings the looped frames). Logs to stdout with times.
#   runner.py            run
#   runner.py --teardown the guard's teardown (the port back to its CONFIG_DB VLANs)
#   DUI_DIE_AT_STEP=n    exit hard (os._exit) when a move reaches step n: a kill between two writes
import importlib.util, json, os, select, sys, time
D = "/tmp/dui-dot1x-test"
spec = importlib.util.spec_from_file_location("l2dcand", D + "/l2d.py")
l2d = importlib.util.module_from_spec(spec); spec.loader.exec_module(l2d)
l2d.DOT1X_RUN = D + "/run"
l2d.DOT1X_SECRET = D + "/secret"
l2d.HOSTAPD = D + "/no-hostapd"
l2d.HOSTAPD_VLAN = D + "/no-marker"
l2d.log = lambda msg, prio=None: print("%.3f LOG %s" % (time.time(), msg), flush=True)
die = os.environ.get("DUI_DIE_AT_STEP")
class L2(object):
    def __init__(self):
        self.db = l2d.DB()
        self.stp_on = False  # the installed l2d maps the VLANs; checked before the run
        self.mapped = set()
        self.conf = {}
g = l2d.Dot1xGuard(L2())
g.copp = lambda on: None
# The rig: VLAN 3998 (APPL_DB only, the default STP instance, forwarding) carries the looped host frames
# to cpu_trap; the guard under test is not told about it, so it neither removes it nor counts it.
RIG = 3998
ra, rs = g.appl_place, g.asic_place
g.appl_place = lambda port: frozenset(m for m in ra(port) if m[0] != RIG)
def asic(port):
    mem, pvid = rs(port)
    return frozenset(m for m in mem if m[0] != RIG), pvid
g.asic_place = asic
if die:
    real = g.move_step
    def step(port):
        mv = g.moves.get(port)
        if mv and mv["step"] >= int(die):
            print("%.3f DIE at step %d" % (time.time(), mv["step"]), flush=True)
            os._exit(9)
        real(port)
    g.move_step = step
# TRACE: what the idle timer is credited with (rig logging only)
rxa, ms, dfr = g.rx_activity, g.mark_seen, g.drain_frames
def rx_activity(port, now):
    before = dict(g.rx)
    rxa(port, now)
    print("%.3f TRACE rx %s -> %s stranger=%.3f" % (now, before.get(port), g.rx.get(port), g.stranger.get(port, 0)), flush=True)
g.rx_activity = rx_activity
def mark_seen(port, mac, now):
    print("%.3f TRACE seen %s" % (now, mac), flush=True)
    ms(port, mac, now)
g.mark_seen = mark_seen
conf = json.load(open(D + "/conf.json"))
if sys.argv[1:] == ["--teardown"]:
    g.l2d.conf = conf
    g.teardown()
    sys.exit(0)
nxt = 0
while True:
    now = time.time()
    if now >= nxt:
        g.sync(conf)
        nxt = now + 2
    r, _, _ = select.select(g.fds(), [], [], 0.02)
    for fd in r:
        g.readable(fd)
    if g.moves:
        g.tick()
