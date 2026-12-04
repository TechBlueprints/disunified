#!/usr/bin/env python3
# join-report.py <run dir> [<run dir>...]  (on the Mac, on a copy of
# /host/rig-join/<label>/ after `join-rig.sh collect <label>`)
#
# disunified docs/drivers/sonic.md 11.48: one run of the join rig reduced to
# what the join promises, in seconds after the gate began (l2d's "every port
# blocking" line; each gate of the run is a section of its own):
#   - the timeline: l2d's gate, join and mstpd lines, the far ends' carrier
#     changes, orchagent held, l2d killed;
#   - for each plain far end (nbr1 a host, nbra the neighbour's plain leg):
#     any carrier up between the gate's start and mstpd's start (the join's
#     fault), and for each carrier up after that, the first BPDU it heard
#     and how long after the carrier;
#   - the aggregate (bond1): its carrier through the gate (it must stay up)
#     and its first BPDU after mstpd's start;
#   - the neighbour's port roles at the end (nbr-ports.json).
# Clocks: watch.log, the journal (short-unix) and tcpdump are the VS's own
# clock, UTC epoch seconds.
import json
import os
import re
import subprocess
import sys

PLAIN = ("nbr1", "nbra")
AGG = "bond1"


def journal(path):
    out = []
    for line in open(path, errors="replace"):
        m = re.match(r"^(\d+\.\d+) \S+ ([^:]+): (.*)$", line.rstrip("\n"))
        if m:
            out.append((float(m.group(1)), m.group(2), m.group(3)))
    return out


def watch(path):
    out = []
    for line in open(path):
        t, _, msg = line.rstrip("\n").partition(" ")
        try:
            out.append((float(t), msg))
        except ValueError:
            pass
    return out


def bpdus(path):
    if not os.path.exists(path):
        return []
    r = subprocess.run(["tcpdump", "-tt", "-n", "-e", "-r", path], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                       universal_newlines=True)
    out = []
    for line in r.stdout.splitlines():
        f = line.split()
        if len(f) > 2:
            out.append((float(f[0]), f[1]))  # time, source MAC
    return out


def report(run):
    label = os.path.basename(run.rstrip("/"))
    j = journal(os.path.join(run, "journal.txt"))
    w = watch(os.path.join(run, "watch.log"))
    l2d = [(t, m) for t, p, m in j if p.startswith("disunified-l2d")]
    # the gates in the run's window (a swss restart's run starts long after the boot's gate)
    w0 = min(t for t, _ in watch(os.path.join(run, "watch.log"))) if os.path.getsize(os.path.join(run, "watch.log")) else 0
    gates = [t for t, m in l2d if m.startswith("spanning tree: every port blocking") and t >= w0 - 30]
    # mstpd's start: the gate's last line, written just before it (the
    # "spanning tree on" line comes after mstpd has taken the bridge)
    starts = [t for t, m in l2d if m.startswith("spanning tree: the chip complete after") or
              m.startswith("spanning tree: the chip not complete after")]
    print("== %s" % label)
    if not gates:
        print("no gate in the run")
        return
    carrier = {d: [(t, m.split()[-1] == "1") for t, m in w if m.startswith("carrier %s " % d)] for d in PLAIN + (AGG,)}
    tx = {d: bpdus(os.path.join(run, "bpdu-%s.pcap" % d)) for d in PLAIN + (AGG,)}
    # the switch's own BPDUs: its ports share the switch's MAC, while nbr0
    # sends from each of its ports' own; nbr1 hears only the switch
    own = set(src for _, src in tx["nbr1"]) | (set(src for _, src in tx[AGG]) & set(src for _, src in tx["nbra"]))
    for i, g in enumerate(gates):
        end = gates[i + 1] if i + 1 < len(gates) else float("inf")
        # the first gate's timeline from the rig's start (a boot's early links
        # and l2d's start), a later one's from 5 s before it
        lo = min(t for t, _ in w) if i == 0 and w else g - 5
        st = next((t for t in starts if g <= t < end), None)
        print("-- gate %d at %.3f (UTC epoch); mstpd started %s" % (i + 1, g, "+%.2f s" % (st - g) if st else "never"))
        events = [(t, "l2d: " + m) for t, m in l2d if lo <= t < end and any(
            k in m for k in ("spanning tree", "join:", "leave", "Bridge was", "started", "chip complete",
                             "first forwarding", "BPDUs"))]
        events += [(t, "rig: " + m) for t, m in w if lo <= t < end and (
            m.startswith("carrier ") and m.split()[1] in PLAIN + (AGG,) or m.startswith("switch carrier ") or
            m.startswith("admin ") or "orchagent" in m or "killed" in m)]
        events += [(t, "%s: %s" % (p, m)) for t, p, m in j if lo <= t < end and p.startswith("systemd") and
                   re.search(r"(Start|Stopp)(ing|ed) .*(swss|syncd|disunified-l2d)", m)]
        for t, e in sorted(events):
            print("%+8.2f  %s" % (t - g, e))
        for d in PLAIN:
            ups = [t for t, up in carrier[d] if up and g <= t < end]
            early = [t for t in ups if st is None or t < st]
            before = [up for t, up in carrier[d] if t < g]
            if before and before[-1]:
                lost = next((t for t, up in carrier[d] if not up and t >= g), None)
                print("%s: linked at the gate's start (before l2d's hold reached the chip), lost %s%s" % (
                    d, "+%.2f" % (lost - g) if lost is not None else "never",
                    " -- FAULT: after mstpd's start" if lost is None or (st is not None and lost >= st) else
                    ", before mstpd's start"))
            print("%s: carrier up %s" % (d, ", ".join("+%.2f" % (t - g) for t in ups) or "never"))
            if early:
                print("   FAULT: linked before mstpd started at %s" % ", ".join("+%.2f" % (t - g) for t in early))
            for t in ups:
                if st is not None and t >= st:
                    # watch.log polls carrier every 20 ms: a BPDU can precede
                    # the logged time; nothing crosses before the carrier came
                    # (the previous carrier down is the bound)
                    lo = max([x for x, up in carrier[d] if not up and x < t] + [st])
                    b = next((x for x, src in tx[d] if x > lo and src in own), None)
                    print("   carrier +%.2f (20 ms poll): first BPDU from the switch %s" % (
                        t - g, "%+.3f s from it" % (b - t) if b is not None else "none"))
        downs = [t for t, up in carrier[AGG] if not up and g <= t < (st or end)]
        state = [up for t, up in carrier[AGG] if t <= g]
        if not state or not state[-1]:
            print("%s (the aggregate): no carrier at the gate's start (no aggregate)" % AGG)
            continue
        b = next((x for x, src in tx[AGG] if st is not None and x >= st and src in own), None)
        print("%s (the aggregate): %s through the gate; first BPDU from the switch after mstpd's start %s" % (
            AGG, "carrier lost at " + ", ".join("+%.2f" % (t - g) for t in downs) if downs else "carrier kept",
            "+%.3f s after it" % (b - st) if b is not None else "none"))
    p = os.path.join(run, "nbr-ports.json")
    if os.path.exists(p) and os.path.getsize(p):
        try:
            ports = json.load(open(p))
            print("neighbour at the end: " + "; ".join("%s %s %s" % (d.get("port"), d.get("role"), d.get("state"))
                                                       for d in ports))
        except ValueError:
            pass


for r in sys.argv[1:]:
    report(r)
