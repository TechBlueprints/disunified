#!/usr/bin/env bash
# join-rig.sh setup | arm <label> [opts] | boot | watch | collect <label> | teardown
#
# disunified docs/drivers/sonic.md 11.48: the join on a lab VS. The switch's
# plain ports must stay dark while spanning tree waits at the gate and link
# only once mstpd runs, which speaks on them from their link-up. Far ends on
# veth pairs made before syncd starts (the VS's SAI binds a port to its ethN
# when it creates it, and takes ethN's link down with the port's admin
# state, so a peer's carrier is what a far end sees):
#
#   switch (the VS)                                   far ends (the VS's init namespace)
#   Ethernet0  (eth1) ------------------------------ nbr1     a host (no bridge)
#   Ethernet8  (eth3) ------------------------------ nbra  \  the neighbour nbr0: RSTP,
#   PortChannel1 = Ethernet20 (eth6) + Ethernet24 (eth7) == bond1 /  run by the switch's mstpd
#                                                    (nbrc + nbrd, 802.3ad, fast)
#
# The neighbour has the aggregate and a plain leg, as the far end of the
# DX010's plain redundant leg has: the ring is closed. nbr0 forwards no data
# between its legs (ebtables FORWARD drop: the VS's data plane is the
# kernel, and a loop of both bridges would storm the VM); its states show
# what it would do. As in gate-rig.sh, one mstpd runs both bridges (a bridge
# in another namespace cannot be in user-space STP mode on the VS).
#
# The switch's own netdevs: on hardware a port's netdev has carrier only
# while the port has link (knet follows the chip), so mstpd sees a dark port
# disabled and sends its first BPDU at the port's link-up (mstp.c PTSM:
# TRANSMIT_INIT keeps newInfo while disabled). The VS's host netdevs keep
# carrier whatever the port's admin state. `watch` models the hardware: each
# 20 ms it sets each rig port's netdev carrier to its far end's
# (`ip link set dev EthernetN carrier on|off`); off with `nocarrier`.
#
# arm options (space-separated after the label):
#   hold=<s>  SIGSTOP orchagent once PortChannel1's members are in ASIC_DB and
#             SIGCONT it <s> s later: the DX010's late chip, the gate waits
#   noagg     the bond's member links stay down: no aggregate links
#   kill=<s>  SIGKILL l2d's main process <s> s after the gate began (STATE_DB
#             DUI_STP_TABLE|Bridge mstpd "waiting for the chip"); systemd
#             starts it again
#
# Outputs under /host/rig-join/<label>/: watch.log (every 20 ms change of the
# far ends' carrier and of the switch's ports' APPL_DB admin state, the
# gate's state, orchagent stopped/continued, l2d killed: UTC epoch seconds),
# bpdu-<far end>.pcap (tcpdump of 01:80:c2:00:00:00 on nbr1, nbra, bond1
# from the boot), and after `collect`: journal.txt, l2d.log, join marker.
# `join-report.py <run dir>` (on the Mac) reduces a run. Run on the VS as
# admin; nothing leaves the VM.
set -uo pipefail
RIG=/host/rig-join
NBR=nbr0
ARMED=$RIG/armed
case "${1:-}" in
setup)
  # once: the bridge stopped (it would undo this config and reinstall its
  # own l2d), PortChannel1 on Ethernet20+24 in Vlan4094, l2.json for the
  # rig, the hook taking nbr0 to user space too, the units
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
for p in ("Ethernet8", "PortChannel1"):
    c["stp"]["ports"][p] = {"enabled": True, "edge": "disabled", "bpdu_guard": False}
json.dump(c, open("/etc/sonic/disunified/l2.json", "w"), indent=2)
EOF
  printf '#!/bin/sh\ncase "$1:$2" in\nBridge:start|Bridge:stop|nbr0:start|nbr0:stop) exit 0 ;;\nesac\nexit 1\n' |
    sudo tee /usr/sbin/bridge-stp >/dev/null
  sudo chmod 755 /usr/sbin/bridge-stp
  sudo mkdir -p $RIG && sudo cp "$0" $RIG/join-rig.sh && sudo chmod 755 $RIG/join-rig.sh
  sudo tee /etc/systemd/system/rig-join-boot.service >/dev/null <<EOF
[Unit]
Description=join rig: the far ends' links before swss
Before=swss.service syncd.service
After=local-fs.target
ConditionPathExists=$ARMED
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$RIG/join-rig.sh boot
[Install]
WantedBy=multi-user.target
EOF
  sudo tee /etc/systemd/system/rig-join-watch.service >/dev/null <<EOF
[Unit]
Description=join rig: the far ends' carrier, the gate, orchagent held back
After=rig-join-boot.service database.service
Before=swss.service syncd.service
ConditionPathExists=$ARMED
[Service]
ExecStart=$RIG/join-rig.sh watch
[Install]
WantedBy=multi-user.target
EOF
  sudo systemctl daemon-reload
  sudo systemctl enable rig-join-boot rig-join-watch
  ;;
arm)
  # the next boot (or `sudo systemctl restart rig-join-watch` for a swss restart) is a run
  sudo mkdir -p "$RIG/$2"
  label=$2; shift 2
  echo "$label $*" | sudo tee $ARMED >/dev/null
  ;;
boot)
  read -r LABEL OPTS < $ARMED
  OUT=$RIG/$LABEL
  mkdir -p "$OUT"
  for p in "eth1 nbr1" "eth3 nbra" "eth6 nbrc" "eth7 nbrd"; do
    set -- $p
    ip link show "$1" >/dev/null 2>&1 || ip link add "$1" type veth peer name "$2"
    ip link set "$1" up
  done
  ip link show bond1 >/dev/null 2>&1 || ip link add bond1 type bond mode 802.3ad lacp_rate fast miimon 100
  for l in nbrc nbrd; do ip link set "$l" down; ip link set "$l" master bond1; done
  ip link show $NBR >/dev/null 2>&1 || ip link add $NBR type bridge
  ip link set nbra master $NBR; ip link set bond1 master $NBR
  for l in nbr1 nbra bond1 $NBR; do ip link set "$l" up; done
  case " $OPTS " in
  *" noagg "*) for l in nbrc nbrd; do ip link set "$l" down; done ;;  # bonding brings a slave up when it enslaves it
  *) for l in nbrc nbrd; do ip link set "$l" up; done ;;
  esac
  ebtables -N RIG_NBR 2>/dev/null; ebtables -F RIG_NBR
  ebtables -A RIG_NBR --logical-in $NBR -j DROP
  ebtables -D FORWARD -j RIG_NBR 2>/dev/null; ebtables -I FORWARD -j RIG_NBR
  for l in nbr1 nbra bond1; do
    nohup tcpdump -i $l -U -w "$OUT/bpdu-$l.pcap" ether dst 01:80:c2:00:00:00 >/dev/null 2>&1 &
  done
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
  echo "$(date +%s.%N) rig up: $OPTS" >> "$OUT/watch.log"
  ;;
watch)
  read -r LABEL OPTS < $ARMED
  OUT=$RIG/$LABEL
  exec python3 - "$OUT/watch.log" "$OPTS" <<'EOF'
import os, signal, subprocess, sys, time
log, opts = sys.argv[1], sys.argv[2].split()
opt = dict(o.split("=", 1) for o in opts if "=" in o)
hold, kill = float(opt.get("hold", 0)), float(opt.get("kill", -1))
def note(msg):
    with open(log, "a") as f:
        f.write("%.3f %s\n" % (time.time(), msg))
def carrier(dev):
    try:
        return open("/sys/class/net/%s/carrier" % dev).read().strip()
    except OSError:
        return "-"
from swsscommon import swsscommon as sw
while True:
    try:
        appl, asic, state = sw.DBConnector("APPL_DB", 0), sw.DBConnector("ASIC_DB", 0), sw.DBConnector("STATE_DB", 0)
        break
    except Exception:
        time.sleep(0.5)
def pids(name):
    out = subprocess.run(["pgrep", "-x", name], stdout=subprocess.PIPE, universal_newlines=True).stdout
    return [int(p) for p in out.split()]
def lag_members():
    return len(asic.keys("ASIC_STATE:SAI_OBJECT_TYPE_LAG_MEMBER:*") or [])
FAR = ("nbr1", "nbra", "nbrc", "nbrd", "bond1")
PORTS = ("Ethernet0", "Ethernet8", "Ethernet20", "Ethernet24")
MIRROR = {"Ethernet0": "nbr1", "Ethernet8": "nbra", "Ethernet20": "nbrc", "Ethernet24": "nbrd"}
mirror = "nocarrier" not in opts
note("watch: %s" % " ".join(opts))
last, stopped, cont_at, gate_at, killed = {}, False, None, None, False
t_end = time.time() + 900
while time.time() < t_end:
    now = {}
    for d in FAR:
        now["carrier " + d] = carrier(d)
    for p in PORTS:
        now["admin " + p] = dict(appl.hgetall("PORT_TABLE:" + p) or {}).get("admin_status", "-")
        if mirror and now["carrier " + MIRROR[p]] in ("0", "1") and carrier(p) in ("0", "1") and \
                carrier(p) != now["carrier " + MIRROR[p]]:
            subprocess.run(["ip", "link", "set", "dev", p, "carrier", "on" if now["carrier " + MIRROR[p]] == "1" else "off"])
        now["switch carrier " + p] = carrier(p)
    now["gate"] = dict(state.hgetall("DUI_STP_TABLE|Bridge") or {}).get("mstpd", "-")
    for k, v in now.items():
        if last.get(k) != v:
            note("%s %s" % (k, v))
    last = now
    if hold > 0 and not stopped and lag_members() and pids("orchagent"):
        for p in pids("orchagent"):
            os.kill(p, signal.SIGSTOP)
        stopped, cont_at = True, time.time() + hold
        note("orchagent stopped (SIGSTOP)")
    if cont_at and time.time() >= cont_at:
        for p in pids("orchagent"):
            os.kill(p, signal.SIGCONT)
        cont_at = None
        note("orchagent continued (SIGCONT)")
    if now["gate"] == "waiting for the chip" and gate_at is None:
        gate_at = time.time()
    if kill >= 0 and not killed and gate_at is not None and time.time() >= gate_at + kill:
        pid = subprocess.run(["systemctl", "show", "-p", "MainPID", "--value", "disunified-l2d"],
                             stdout=subprocess.PIPE, universal_newlines=True).stdout.strip()
        if pid and pid != "0":
            os.kill(int(pid), signal.SIGKILL)
            note("l2d killed (SIGKILL) pid %s" % pid)
        killed = True
    time.sleep(0.02)
note("watch: done")
EOF
  ;;
collect)
  OUT=$RIG/$2
  sudo journalctl -b -o short-unix --no-pager | sudo tee "$OUT/journal.txt" >/dev/null
  grep -E 'disunified-l2d|mstpd\[|swss.service|syncd.service' "$OUT/journal.txt" | sudo tee "$OUT/l2d.log" >/dev/null
  sudo cat /run/disunified-l2d/join 2>/dev/null | sudo tee "$OUT/join-marker.txt" >/dev/null
  sudo pkill -x tcpdump; sleep 1
  sudo /usr/local/sbin/mstpctl -f json showportdetail $NBR | sudo tee "$OUT/nbr-ports.json" >/dev/null
  sudo /usr/local/sbin/mstpctl -f json showportdetail Bridge | sudo tee "$OUT/bridge-ports.json" >/dev/null
  sudo chown -R admin "$OUT"
  ls -la "$OUT"
  ;;
teardown)
  sudo rm -f $ARMED
  sudo systemctl disable --now rig-join-watch rig-join-boot
  sudo rm -f /etc/systemd/system/rig-join-boot.service /etc/systemd/system/rig-join-watch.service
  sudo systemctl daemon-reload
  echo "reboot, then put the switch back as it was (PortChannel1 out, the bridge's l2d, the bridge enabled)"
  ;;
*)
  sed -n '2,40p' "$0"; exit 2 ;;
esac
