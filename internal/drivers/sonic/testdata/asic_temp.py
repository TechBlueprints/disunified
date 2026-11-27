# disunified-asic-temp (asic-temp.py) against the DX010's own keyspace events
# (docs/drivers/sonic.md 11.15): the capture is every event of STATE_DB
# ASIC_TEMPERATURE_INFO for 95 s on 2026-11-27, three HSETs per 10 s poll,
# and the key's fields 0.3 s after each burst.
#
# A fake redis serves the events at their captured times on a virtual clock
# (sleep and get_message's timeout move it) and answers HGETALL with the
# fields read after the event's burst. The run ends QUIET + 5 s after the
# last event, so the quiet path (subscribing again) runs once.
#
# usage: asic_temp.py <asic-temp.py> <capture> <scenario> <dir>
#   scenario: replay (as captured), zeros (the third poll's fields all 0, as
#   orchagent writes them before its first poll), garbage (the fifth poll's
#   maximum_temperature "N/A"), del (the key deleted after the sixth poll)
#
# Prints one line per event of interest:
#   WRITE <virtual time> <file's lines joined by |>
#   REMOVE <virtual time>
#   LOG <message>
#   SUBSCRIBE <channel>
import importlib.util
import json
import os
import sys

script, capture, scenario, out_dir = sys.argv[1:5]


class Stop(Exception):
    pass


rows = [json.loads(line) for line in open(capture)]
events = []  # (t, event, fields after the burst)
for r in rows:
    if "event" in r:
        events.append([r["t"], r["event"], None])
    elif "fields" in r:
        for e in events:
            if e[2] is None:
                e[2] = r["fields"]
burst = {}  # event index -> poll number
n = -1
last = None
for i, e in enumerate(events):
    if last is None or e[0] - last > 1:
        n += 1
    burst[i] = n
    last = e[0]
for i, e in enumerate(events):
    p = burst[i]
    if scenario == "zeros" and p == 2:
        e[2] = {k: "0" for k in e[2]}
    if scenario == "garbage" and p == 4:
        e[2] = dict(e[2], maximum_temperature="N/A")
if scenario == "del":
    t6 = max(e[0] for i, e in enumerate(events) if burst[i] == 5)
    events.insert([i for i, e in enumerate(events) if e[0] > t6][0], [t6 + 1.0, "del", {}])

clock = {"now": events[0][0] - 1.0}
end = events[-1][0]


class PubSub(object):
    def __init__(self, r):
        self.r = r

    def subscribe(self, channel):
        print("SUBSCRIBE %s" % channel)

    def get_message(self, timeout=0):
        if self.r.next < len(events) and events[self.r.next][0] <= clock["now"] + timeout:
            e = events[self.r.next]
            clock["now"] = max(clock["now"], e[0])
            self.r.next += 1
            self.r.current = e[2]
            return {"type": "message", "data": e[1].encode()}
        clock["now"] += timeout
        if clock["now"] > end + mod.QUIET + 5:
            raise Stop()
        return None

    def close(self):
        pass


class Redis(object):
    def __init__(self):
        self.next = 0
        self.current = {}

    def pubsub(self, ignore_subscribe_messages=False):
        return PubSub(self)

    def hgetall(self, key):
        assert key == "ASIC_TEMPERATURE_INFO", key
        return {k.encode(): v.encode() for k, v in (self.current or {}).items()}


spec = importlib.util.spec_from_file_location("asic_temp", script)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
mod.log = lambda msg: print("LOG %s" % msg)

out = os.path.join(out_dir, "platform_cache", "disunified", "asic-temp")
real_write, real_remove = mod.write, mod.remove


def write(path, degrees, when):
    real_write(path, degrees, when)
    with open(path) as f:
        print("WRITE %.3f %s" % (clock["now"], "|".join(f.read().split("\n"))))


def remove(path):
    real_remove(path)
    assert not os.path.exists(path)
    print("REMOVE %.3f" % clock["now"])


mod.write, mod.remove = write, remove


def sleep(s):
    clock["now"] += s


try:
    mod.run(Redis(), 6, out, False, clock=lambda: clock["now"], monotonic=lambda: clock["now"], sleep=sleep)
except Stop:
    pass
print("END %s" % ("file" if os.path.exists(out) else "nofile"))
