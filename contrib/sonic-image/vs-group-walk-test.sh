#!/usr/bin/env bash
# vs-group-walk-test.sh setup | run <label> [cycles] | teardown -- disunified
# docs/drivers/sonic.md §8.17: a port that is the last member of several groups
# stops forwarding, over and over, on a SONiC VS with the IGMP-snooping build and
# disunified-l2d (mstpd) running. Run on the VS as admin; nothing leaves the VM.
#
# Host h1 is behind Ethernet8, h2 behind Ethernet16, both tagged in VLAN 100 (on
# the virtual switch l2mcd sees an untagged frame without its VLAN and skips it).
# h2 joins the KEPT lowest groups of 239.1.3.1..GROUPS and h1 joins all of them.
# Then h1's leg sends the switch its own BPDU back, so mstpd takes Ethernet8 for
# a loop and blocks it, and reopens it when that BPDU's information runs out.
# l2mcd drops Ethernet8's memberships at the block: the KEPT groups must stay
# with Ethernet16, the others must go, and l2mcd must be the same process after.
# Every second cycle h2 also takes the upper half of the groups over from h1
# (a member moving between two ports) and the FDB is flushed, as l2d does itself
# at each topology change. Before sonic-l2mcd 0020 l2mcd aborts at the first block:
#   common/avl.c: trav_refresh: Assertion `i != NULL' failed.
# `run` swaps nothing itself: install the l2mcd under test first (docker cp into
# the l2mcd container, supervisorctl restart l2mcd).
set -uo pipefail
VID=100; GROUPS_N=24; KEPT=3
A=Ethernet8; H=Ethernet16                        # the VS lane map: eth3, eth5
OUT=$HOME/igmp-vs-test
PY=/tmp/vs-group-walk.py
PASS=0; FAIL=0
ok()  { echo "  ok    $*"; PASS=$((PASS + 1)); }
bad() { echo "  FAIL  $*"; FAIL=$((FAIL + 1)); }
ns()  { local n=$1; shift; sudo ip netns exec "$n" "$@"; }
waitfor() { local t=$1; shift; for _ in $(seq 1 $((t * 5))); do "$@" >/dev/null 2>&1 && return 0; sleep 0.2; done; return 1; }
brstate() { cat /sys/class/net/$1/brport/state; }           # BR_STATE_*: 3 forwarding, 4 blocking
members() { sonic-db-cli APPL_DB keys "L2MC_MEMBER_TABLE:Vlan$VID:*:239.1.3.*:$1" | grep -c .; }
has()   { [ "$(members "$1")" = "$2" ]; }
isstate() { [ "$(brstate "$1")" = "$2" ]; }
asserts() { sudo grep -ah 'l2mcd.*Assertion' /var/log/syslog /var/log/l2mcd.log 2>/dev/null; }
# an aborted process stays in the table while its core is handled (minutes, when
# that runs a techsupport), so "alive" is the same pid and no core being written
alive() { [ -n "$1" ] && [ "$(pid)" = "$1" ] && sudo grep -q '^CoreDumping:[[:space:]]*0' /proc/$1/status; }
pid()   { docker top l2mcd -eo pid,comm 2>/dev/null | awk '$2 == "l2mcd" {print $1}'; }

write_py() {
  cat > $PY <<'EOF'
# report <leg> <first> <last>: one IGMPv3 report, TO_EXCLUDE {} for 239.1.3.first..last
# leave  <leg> <first> <last>: the same with TO_INCLUDE {}
# echo   <leg>: wait for the switch's BPDU on the leg and send it back
import socket, struct, sys, time
def csum(b):
    if len(b) % 2: b += b"\0"
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
cmd, leg = sys.argv[1], sys.argv[2]
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3)); s.bind((leg, 0))
if cmd == "echo":
    s.settimeout(1); end = time.time() + 10
    while time.time() < end:
        try: f, a = s.recvfrom(2048)
        except socket.timeout: continue
        if a[2] != socket.PACKET_OUTGOING and f[:6] == bytes.fromhex("0180c2000000"):
            s.send(f); print("sent the switch its own BPDU back (%d bytes)" % len(f)); sys.exit(0)
    sys.exit("no BPDU from the switch")
first, last = int(sys.argv[3]), int(sys.argv[4])
rec = b"".join(struct.pack("!BBH4s", 4 if cmd == "report" else 3, 0, 0, bytes([239, 1, 3, g])) for g in range(first, last + 1))
igmp = struct.pack("!BBHHH", 0x22, 0, 0, 0, last - first + 1) + rec
igmp = igmp[:2] + struct.pack("!H", csum(igmp)) + igmp[4:]
ip = struct.pack("!BBHHHBBH4s4s", 0x46, 0xc0, 24 + len(igmp), 0, 0, 1, 2, 0, socket.inet_aton("192.0.2.%d" % (11 if leg == "h1eth" else 12)), socket.inet_aton("224.0.0.22")) + b"\x94\x04\x00\x00"
ip = ip[:10] + struct.pack("!H", csum(ip)) + ip[12:]
mac = bytes.fromhex(open("/sys/class/net/%s/address" % leg).read().strip().replace(":", ""))
s.send(bytes.fromhex("01005e000016") + mac + b"\x81\x00\x00\x64\x08\x00" + ip + igmp)
EOF
}

case "${1:-}" in
setup)
  made=0
  for p in "eth3 h1 h1eth" "eth5 h2 h2eth"; do
    set -- $p
    ip link show "$1" >/dev/null 2>&1 && continue
    made=1
    sudo ip netns add "$2" 2>/dev/null || true
    sudo ip link add "$1" type veth peer name "$3"
    sudo ip link set "$3" netns "$2"
    sudo ip link set "$1" up
    ns "$2" sysctl -qw net.ipv6.conf.all.disable_ipv6=1
    ns "$2" ip link set "$3" up
  done
  # the virtual switch binds a new ethN only when swss starts
  [ $made = 1 ] && sudo systemctl restart swss
  sonic-db-cli CONFIG_DB exists "VLAN|Vlan$VID" | grep -q 1 || sudo config vlan add $VID
  for p in $A $H; do
    sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan$VID|$p" | grep -q 1 || sudo config vlan member add $VID $p
  done
  [ "$(show feature status | awk '$1 == "l2mcd" {print $2}')" = enabled ] || sudo config feature state l2mcd enabled
  echo "setup done; wait for the ports, then run" ;;
run)
  L=${2:?label}; N=${3:-6}; D=$OUT/walk-$L; mkdir -p "$D"; write_py; A0=$(asserts | grep -c .)
  waitfor 60 bash -c 'docker exec l2mcd supervisorctl status l2mcd l2mcmgrd | grep -c RUNNING | grep -qx 2' || { echo "l2mcd not running"; exit 2; }
  waitfor 60 isstate $A 3 && waitfor 60 isstate $H 3 || { echo "$A $(brstate $A), $H $(brstate $H): not forwarding"; exit 2; }
  [ "$(cat /sys/class/net/Bridge/bridge/stp_state)" = 2 ] || { echo "no user-space STP: is disunified-l2d running?"; exit 2; }
  sudo config igmp-snooping enable $VID; sudo config igmp-snooping version $VID 3; sleep 3
  [ "$(sonic-db-cli CONFIG_DB hget "L2MC|Vlan$VID" enabled)" = true ] || { echo "snooping on Vlan$VID does not stay on: is a bridge reconciling this switch?"; exit 2; }
  docker exec l2mcd sha256sum /usr/bin/l2mcd | tee "$D/l2mcd.sha256" | cut -c1-12 | sed "s/^/== $L: l2mcd /"
  for c in $(seq 1 "$N"); do
    was=$(pid)
    if [ $((c % 2)) = 0 ]; then              # the upper half moves from h1 to h2, then back to h1 alone
      ns h1 python3 $PY report h1eth 1 $GROUPS_N; sleep 0.5
      ns h1 python3 $PY leave h1eth 13 $GROUPS_N; ns h2 python3 $PY report h2eth 13 $GROUPS_N; sleep 0.5
      ns h2 python3 $PY leave h2eth 13 $GROUPS_N; sudo sonic-clear fdb all >/dev/null 2>&1
    fi
    ns h2 python3 $PY report h2eth 1 $KEPT; ns h1 python3 $PY report h1eth 1 $GROUPS_N
    waitfor 10 has $A $GROUPS_N || { bad "cycle $c: $(members $A) of $GROUPS_N memberships on $A (l2mcd pid '$(pid)')"; break; }
    ns h1 python3 $PY echo h1eth >/dev/null || { bad "cycle $c: no BPDU"; break; }
    waitfor 8 isstate $A 4 || { bad "cycle $c: $A did not block"; break; }
    waitfor 5 has $A 0; gone=$(members $A); kept=$(members $H)
    printf '%s cycle %s: %s blocked; rows on it %s, on %s %s\n' "$(date -u +%T)" "$c" $A "$gone" $H "$kept" | tee -a "$D/cycles.txt"
    if alive "$was"; then ok "cycle $c: l2mcd runs on"; else bad "cycle $c: l2mcd (pid $was) died at the block, $gone rows left on $A"; break; fi
    [ "$gone" = 0 ] && [ "$kept" -ge $KEPT ] && ok "cycle $c: $A's memberships gone, the $KEPT kept groups with $H" || bad "cycle $c: $gone rows left on $A, $kept on $H"
    waitfor 45 isstate $A 3 || { bad "cycle $c: $A did not reopen"; break; }
  done
  asserts | tail -n +$((A0 + 1)) | tee "$D/assertion.txt"
  echo; echo "vs-group-walk-test $L: $PASS ok, $FAIL failed; outputs in $D"
  exit $(( FAIL > 0 )) ;;
teardown)
  sudo config igmp-snooping disable $VID
  for p in $A $H; do sudo config vlan member del $VID $p; done; sudo config vlan del $VID
  for n in h1 h2; do sudo ip netns del $n; done ;;
*) sed -n 2,21p "$0"; exit 2 ;;
esac
