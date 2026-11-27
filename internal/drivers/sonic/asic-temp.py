#!/usr/bin/python3
# disunified-asic-temp: the switch chip's own temperature as a file pmon's
# fancontrol reads (docs/drivers/sonic.md 11.15). Installed by the disunified
# bridge's sonic driver as /usr/local/sbin/disunified-asic-temp and run by
# disunified-asic-temp.service.
#
# orchagent's ASIC sensors poller (CONFIG_DB ASIC_SENSORS, which the driver
# turns on) writes STATE_DB ASIC_TEMPERATURE_INFO every interval: the eight
# die monitors (temperature_0..7) and maximum_temperature, whole degrees C,
# in three HSETs a few tens of milliseconds apart. This program waits for
# each poll's keyspace events, lets the burst settle, reads the key and
# writes
#
#     <seconds since the epoch>\n<millidegrees>\n
#
# to OUT (tmpfs; pmon sees /var/run/platform_cache read-only): the time of
# the poll and its highest field. The time comes first, so a fancontrol
# without 0017 that takes the file for a plain sensor reads millions of
# degrees and runs the fans at full. The kit's fancontrol (sonic-buildimage
# 0017, SENSORAGE=1) runs the fans at full while that time is older than the
# table's MAXAGE, so a poller that stops, a database that goes away and this
# program dying all end in full fans, and a reading resumes the table.
#
# A reading with any field that is not a whole number from 1 to 199 (the
# zeros orchagent writes before its first poll, and a poller that was off)
# removes the file at once: full fans without waiting for the age.
# Stopping leaves the file: it ages out, so a restart within the age does
# not blip the fans.
#
# --print writes each reading to stdout instead and touches nothing: what a
# capture runs.
import os
import sys
import time

KEY = "ASIC_TEMPERATURE_INFO"
OUT = "/var/run/platform_cache/disunified/asic-temp"
SETTLE = 0.3  # the poll's three HSETs land within about 60 ms
QUIET = 60.0  # no event for this long: subscribe afresh (a dead connection)


def log(msg):
    sys.stdout.write("disunified-asic-temp: %s\n" % msg)
    sys.stdout.flush()


def reading(fields):
    """The die's temperature in whole degrees from the key's fields, None
    when there is none to trust."""
    vals = []
    for k, v in fields.items():
        k = k.decode() if isinstance(k, bytes) else k
        v = v.decode() if isinstance(v, bytes) else v
        if k == "maximum_temperature" or k.startswith("temperature_"):
            try:
                n = int(v)
            except ValueError:
                return None
            if n < 1 or n > 199:
                return None
            vals.append(n)
    return max(vals) if vals else None


def write(path, degrees, when):
    d = os.path.dirname(path)
    os.makedirs(d, mode=0o755, exist_ok=True)
    tmp = "%s.%d" % (path, os.getpid())
    with open(tmp, "w") as f:
        f.write("%d\n%d\n" % (int(when), degrees * 1000))
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)


def remove(path):
    try:
        os.unlink(path)
    except FileNotFoundError:
        pass


def run(r, db, out, printing, clock=time.time, monotonic=time.monotonic, sleep=time.sleep):
    channel = "__keyspace@%d__:%s" % (db, KEY)
    had = None  # the last outcome logged: True a reading, False none
    quiet_logged = False
    while True:
        p = r.pubsub(ignore_subscribe_messages=True)
        p.subscribe(channel)
        last = monotonic()
        while True:
            left = QUIET - (monotonic() - last)
            if left <= 0:
                break
            m = p.get_message(timeout=left)
            if m is None:
                continue
            last = monotonic()
            quiet_logged = False
            event = m.get("data")
            event = event.decode() if isinstance(event, bytes) else event
            if event in ("del", "expired", "evicted"):
                n = None
            else:
                sleep(SETTLE)
                while p.get_message(timeout=0) is not None:
                    pass
                n = reading(r.hgetall(KEY))
            when = clock()
            if printing:
                sys.stdout.write("%.3f %s\n" % (when, n if n is not None else "-"))
                sys.stdout.flush()
            elif n is None:
                remove(out)
            else:
                write(out, n, when)
            if (n is not None) != had:
                had = n is not None
                log("%d C from %s" % (n, KEY) if had else "no reading in %s; %s removed" % (KEY, out))
        p.close()
        if not quiet_logged:
            log("no poll of %s for %d s; subscribing again (the file ages out meanwhile)" % (KEY, QUIET))
            quiet_logged = True


def main():
    import redis
    from swsscommon.swsscommon import SonicDBConfig

    if not SonicDBConfig.isInit():
        SonicDBConfig.initialize()
    db = SonicDBConfig.getDbId("STATE_DB")
    r = redis.Redis(unix_socket_path=SonicDBConfig.getDbSock("STATE_DB"), db=db, socket_timeout=10)
    printing = "--print" in sys.argv[1:]
    log("started%s" % (" (printing only)" if printing else ", writing " + OUT))
    run(r, db, OUT, printing)


if __name__ == "__main__":
    main()
