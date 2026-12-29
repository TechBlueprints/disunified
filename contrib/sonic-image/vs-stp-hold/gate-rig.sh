#!/usr/bin/env bash
# gate-rig.sh setup | arm <label> [stop_secs] | boot | watch | collect <label> | teardown
#
# disunified docs/drivers/sonic.md 11.46: the release gate on a lab VS. A
# neighbour switch with two legs to the VS, one single port and one LACP
# aggregate, runs RSTP; at the VS's boot orchagent is held back (SIGSTOP once
# the aggregate's members are in ASIC_DB, SIGCONT `stop_secs` later), as the
# DX010's orchagent ran about 20 s behind at its 2026-12-03 boot. Run on the
# VS as admin; nothing leaves the VM.
#
#   switch (the VS)                              neighbour (nbr0, the VS's init namespace)
#   Ethernet8  (eth3) ---------------------------- nbra            path cost 800
#   PortChannel1 = Ethernet20 (eth6) + Ethernet24 (eth7) == bond1 = nbrc + nbrd (802.3ad, fast)
#                                                                  path cost 266
#
# The neighbour is a kernel bridge in the VS's own network namespace: a bridge
# in another namespace cannot be in user-space STP mode, so one mstpd runs
# both bridges (the switch's Bridge through l2d, nbr0 added here). nbr0's
# priority is mstpd's default (32768), the switch's 4096 (l2.json): the
# switch is the root, and the neighbour should take the aggregate as its root
# port and hold the single leg as an alternate. nbr0 forwards no data between
# its legs (ebtables FORWARD drop): the VS's data plane is the kernel, and a
# loop of both bridges would storm the VM; the states still show it.
#
# The chip's LAG member: the VS's data plane ignores ASIC_DB's
# SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE / EGRESS_DISABLE. The DX010's boot
# suggests (docs/drivers/sonic.md 11.45.5, inferred, not proven) that no BPDU
# crossed an aggregate while its members were disabled. `watch` models that:
# while any member of PortChannel1 is disabled (or absent) in ASIC_DB, BPDUs
# are dropped at the ingress of the aggregate's member links on both sides
# (tc flower on Ethernet20, Ethernet24, nbrc and nbrd, below the team and the
# bond: ebtables cannot do it, the kernel hands a BPDU to mstpd's socket
# without the bridge's netfilter hooks; LACP, 01:80:c2:00:00:02, still
# runs). Off with `nochip` in the armed label's options.
#
# Outputs under /host/rig/<label>/: watch.log (orchagent stopped/continued,
# the model's drop on and off, each LAG member's state, with times),
# bpdu-<leg>.pcap (tcpdump on nbra and bond1 from the boot), and after
# `collect`: journal.txt (journalctl -b -o short-precise), sairedis.rec,
# l2d.log, kernel.log.
set -uo pipefail
RIG=/host/rig
NBR=nbr0
ARMED=$RIG/armed
case "${1:-}" in
setup)
  # once: the bridge stopped (it would undo this config and reinstall l2d),
  # PortChannel1 on Ethernet20+24 in Vlan4094, l2.json for the rig, the
  # hook taking nbr0 to user space too, the units
  sudo systemctl disable --now disunified
  if ! sonic-db-cli CONFIG_DB exists 'PORTCHANNEL|PortChannel1' | grep -q 1; then
    sudo config vlan member del 4094 Ethernet20
    sudo config vlan member del 4094 Ethernet24
    sudo config portchannel add PortChannel1 --fast-rate true --min-links 1
    sudo config portchannel member add PortChannel1 Ethernet20
    sudo config portchannel member add PortChannel1 Ethernet24
    sudo config vlan member add -u 4094 PortChannel1
  fi
  sudo config save -y
  sudo python3 - <<'EOF'
import json
c = json.load(open("/etc/sonic/disunified/l2.json"))
c["stp"]["enabled"] = True
c["stp"]["priority"] = 4096
# switch-to-switch links: auto edge off, as the controller pins them once
# seen non-edge (the DX010's inter-switch ports, docs/drivers/sonic.md 11.23.3)
for p in ("Ethernet8", "PortChannel1"):
    c["stp"]["ports"][p] = {"enabled": True, "edge": "disabled", "bpdu_guard": False}
json.dump(c, open("/etc/sonic/disunified/l2.json", "w"), indent=2)
EOF
  printf '#!/bin/sh\ncase "$1:$2" in\nBridge:start|Bridge:stop|nbr0:start|nbr0:stop) exit 0 ;;\nesac\nexit 1\n' |
    sudo tee /usr/sbin/bridge-stp >/dev/null
  sudo chmod 755 /usr/sbin/bridge-stp
  sudo mkdir -p $RIG && sudo cp "$0" $RIG/gate-rig.sh && sudo chmod 755 $RIG/gate-rig.sh
  sudo tee /etc/systemd/system/rig-boot.service >/dev/null <<EOF
[Unit]
Description=gate rig: the neighbour's links before swss
Before=swss.service syncd.service
After=local-fs.target
ConditionPathExists=$ARMED
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$RIG/gate-rig.sh boot
[Install]
WantedBy=multi-user.target
EOF
  sudo tee /etc/systemd/system/rig-watch.service >/dev/null <<EOF
[Unit]
Description=gate rig: orchagent held back, the chip's LAG member modelled
After=rig-boot.service
ConditionPathExists=$ARMED
[Service]
ExecStart=$RIG/gate-rig.sh watch
[Install]
WantedBy=multi-user.target
EOF
  sudo systemctl daemon-reload
  sudo systemctl enable rig-boot rig-watch
  ;;
arm)
  # the next boot is a run: arm <label> [stop_secs] [nochip]
  sudo mkdir -p "$RIG/$2"
  echo "$2 ${3:-20} ${4:-chip}" | sudo tee $ARMED >/dev/null
  ;;
boot)
  read -r LABEL _ _ < $ARMED
  OUT=$RIG/$LABEL
  mkdir -p "$OUT"
  for p in "eth3 nbra" "eth6 nbrc" "eth7 nbrd"; do
    set -- $p
    ip link show "$1" >/dev/null 2>&1 || ip link add "$1" type veth peer name "$2"
    ip link set "$1" up
  done
  ip link show bond1 >/dev/null 2>&1 || ip link add bond1 type bond mode 802.3ad lacp_rate fast miimon 100
  for l in nbrc nbrd; do ip link set "$l" down; ip link set "$l" master bond1; done
  ip link show $NBR >/dev/null 2>&1 || ip link add $NBR type bridge
  ip link set nbra master $NBR; ip link set bond1 master $NBR
  for l in nbra nbrc nbrd bond1 $NBR; do ip link set "$l" up; done
  # nbr0 bridges no data between its legs (see the top)
  ebtables -N RIG_NBR 2>/dev/null; ebtables -F RIG_NBR
  ebtables -A RIG_NBR --logical-in $NBR -j DROP
  ebtables -D FORWARD -j RIG_NBR 2>/dev/null; ebtables -I FORWARD -j RIG_NBR
  # tcpdump from the boot on the neighbour's legs (what crossed the switch's ports)
  for l in nbra bond1; do
    nohup tcpdump -i $l -U -w "$OUT/bpdu-$l.pcap" ether dst 01:80:c2:00:00:00 >/dev/null 2>&1 &
  done
  # the neighbour's RSTP: user space through the shared mstpd
  pgrep -x mstpd >/dev/null || /usr/local/sbin/mstpd -v 2
  echo 1 > /sys/class/net/$NBR/bridge/stp_state
  /usr/local/sbin/mstpctl addbridge $NBR
  /usr/local/sbin/mstpctl setforcevers $NBR rstp
  for l in nbra bond1; do
    /usr/local/sbin/mstpctl setportautoedge $NBR $l no
    /usr/local/sbin/mstpctl setportadminedge $NBR $l no
  done
  /usr/local/sbin/mstpctl setportpathcost $NBR nbra 800
  /usr/local/sbin/mstpctl setportpathcost $NBR bond1 266
  echo "$(date -u +%H:%M:%S.%N) rig up: $(cat /sys/class/net/$NBR/bridge/stp_state)" >> "$OUT/watch.log"
  ;;
watch)
  read -r LABEL STOP CHIP < $ARMED
  OUT=$RIG/$LABEL
  exec python3 - "$OUT/watch.log" "$STOP" "$CHIP" <<'EOF'
import datetime, os, signal, subprocess, sys, time
log, stop, chip = sys.argv[1], float(sys.argv[2]), sys.argv[3] == "chip"
def note(msg):
    with open(log, "a") as f:
        f.write("%s %s\n" % (datetime.datetime.utcnow().strftime("%H:%M:%S.%f"), msg))
from swsscommon import swsscommon as sw
while True:
    try:
        asic = sw.DBConnector("ASIC_DB", 0)
        counters = sw.DBConnector("COUNTERS_DB", 0)
        break
    except Exception:
        time.sleep(0.5)
def pids():
    out = subprocess.run(["pgrep", "-x", "orchagent"], stdout=subprocess.PIPE, universal_newlines=True).stdout
    return [int(p) for p in out.split()]
def members():
    """PortChannel1's members in ASIC_DB: port name -> enabled."""
    names = {v: k for k, v in dict(counters.hgetall("COUNTERS_PORT_NAME_MAP") or {}).items()}
    out = {}
    for k in asic.keys("ASIC_STATE:SAI_OBJECT_TYPE_LAG_MEMBER:*") or []:
        h = dict(asic.hgetall(k) or {})
        out[names.get(h.get("SAI_LAG_MEMBER_ATTR_PORT_ID"), h.get("SAI_LAG_MEMBER_ATTR_PORT_ID"))] = \
            h.get("SAI_LAG_MEMBER_ATTR_INGRESS_DISABLE") != "true" and h.get("SAI_LAG_MEMBER_ATTR_EGRESS_DISABLE") != "true"
    return out
DEVS = ("Ethernet20", "Ethernet24", "nbrc", "nbrd")
def tc(*a):
    return subprocess.run(["/usr/sbin/tc"] + list(a), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode
def drop(on):
    for dev in DEVS:
        if on:
            tc("qdisc", "add", "dev", dev, "clsact")
            tc("filter", "replace", "dev", dev, "ingress", "pref", "10", "handle", "1", "protocol", "all",
               "flower", "dst_mac", "01:80:c2:00:00:00", "action", "drop")
        else:
            tc("filter", "del", "dev", dev, "ingress", "pref", "10")
dropping, stopped, cont_at, last, again = None, False, None, None, 0.0
note("watch: orchagent held %.0f s once the LAG members are in ASIC_DB; chip model %s" % (stop, "on" if chip else "off"))
t_end = time.time() + 600
while time.time() < t_end:
    m = members()
    if m != last:
        note("LAG members in ASIC_DB: %s" % (", ".join("%s %s" % (k, "enabled" if v else "disabled") for k, v in sorted(m.items())) or "none"))
        last = m
    if m and not stopped and stop > 0 and pids():
        for p in pids():
            os.kill(p, signal.SIGSTOP)
        stopped, cont_at = True, time.time() + stop
        note("orchagent stopped (SIGSTOP)")
    if cont_at and time.time() >= cont_at:
        for p in pids():
            os.kill(p, signal.SIGCONT)
        cont_at = None
        note("orchagent continued (SIGCONT)")
    if chip:
        want = not m or not all(m.values())
        if want != dropping or (want and time.time() >= again):
            drop(want)  # again each second while on: the Ethernet netdevs come and go with syncd
            again = time.time() + 1.0
        if want != dropping:
            dropping = want
            note("chip model: BPDUs %s on the aggregate" % ("dropped" if want else "pass"))
    time.sleep(0.05)
note("watch: done")
EOF
  ;;
collect)
  OUT=$RIG/$2
  sudo journalctl -b -o short-precise --utc --no-pager | sudo tee "$OUT/journal.txt" >/dev/null
  grep -E 'disunified-l2d|mstpd\[' "$OUT/journal.txt" | sudo tee "$OUT/l2d.log" >/dev/null
  grep -E 'kernel: (Bridge|nbr0): port' "$OUT/journal.txt" | sudo tee "$OUT/kernel.log" >/dev/null
  sudo cp /var/log/swss/sairedis.rec "$OUT/sairedis.rec"
  sudo pkill -x tcpdump; sleep 1
  sudo /usr/local/sbin/mstpctl -f json showportdetail $NBR | sudo tee "$OUT/nbr-ports.json" >/dev/null
  sudo /usr/local/sbin/mstpctl -f json showportdetail Bridge | sudo tee "$OUT/bridge-ports.json" >/dev/null
  sudo chown -R admin "$OUT"
  ls -la "$OUT"
  ;;
teardown)
  sudo rm -f $ARMED
  sudo systemctl disable rig-boot rig-watch
  sudo rm -f /etc/systemd/system/rig-boot.service /etc/systemd/system/rig-watch.service
  sudo systemctl daemon-reload
  echo "reboot, then put the switch back as it was (PortChannel1 out, the bridge enabled)"
  ;;
*)
  sed -n '2,40p' "$0"; exit 2 ;;
esac
