#!/usr/bin/env bash
# vs-stp-test.sh setup | run <label> | setup-lag | run-lag <label> | teardown -- disunified docs/drivers/sonic.md
# §11.43: IGMP across a port that spanning tree holds, on a SONiC VS with the
# IGMP-snooping build. Run on the VS as admin; nothing leaves the VM.
#
# The topology is the DX010's of 2026-11-25 in small: a neighbour that runs no
# STP (network namespace nbr, a Linux bridge nbr0) cabled to two ports of the
# switch, nbra -> Ethernet8 and nbrb -> Ethernet12, and a host h3 behind
# Ethernet16; all three tagged in Vlan100. The switch's kernel bridge runs in
# user-space STP mode, as under disunified-l2d, with the states set by hand
# (mstpd's own netlink call, RTM_SETLINK AF_BRIDGE): Ethernet8 and Ethernet16
# forwarding, Ethernet12 blocking. On the VS the kernel bridge is the data plane,
# so ordinary frames do not loop; l2mcd's sockets on the port netdevs are what
# this tests. `run` swaps nothing itself: install the l2mcd under test first
# (docker cp into the l2mcd container, supervisorctl restart l2mcd l2mcmgrd).
#
#   R  receive: nbr sends a query and a report on nbrb (Ethernet12, blocking).
#      Ethernet12 must not become a router port or a member, and nothing may come
#      out of Ethernet8 (nbr's own frames returned) or Ethernet16.
#   T  send: nbr queries on nbra (Ethernet8, forwarding) and h3 joins the group.
#      Nothing may leave Ethernet12; h3 sees the query and nbra h3's report (the
#      controls: snooping works on the forwarding ports).
#   L  leave: nbrb taken out of nbr0 (no loop), Ethernet12 forwarding, nbr's
#      query and report on it make it a router port and a member; Ethernet12
#      blocking again: both rows gone from APPL_DB.
#   O  off: the bridge's STP off (every port forwarding, as with l2d off or a
#      stock image), nbrb still out of nbr0: h3's join learned, nbr's query on
#      nbra reaches h3 and Ethernet12.
# Outputs under ~/igmp-vs-test/stp-<label>/ (pcaps of each leg, the APPL_DB rows,
# nbr0's "own address" kernel lines).
#
# setup-lag / run-lag: the same with LAGs, as on the DX010 (its links to the
# gateway and to the 25G aggregation are PortChannels). PortChannel1 = Ethernet20
# + Ethernet24 (eth6, eth7) forwarding, PortChannel2 = Ethernet28 + Ethernet32
# (eth8, eth9) blocking, each to an 802.3ad bond of nbr's (bond1: nbrc, nbrd;
# bond2: nbre, nbrf) in nbr0; nbra and nbrb are out of nbr0 for these runs.
#   L1 the forwarding LAG: a query heard on a member makes the PortChannel, not
#      the member, a router port; h3's report goes out of it; nothing goes out
#      of the blocking LAG; l2mcd_ctl shows members "(LAG)" and the states.
#   L2 the blocking LAG: a query and a report heard on its member make nothing,
#      are forwarded nowhere, and are counted (not-fwd).
#   L3 the blocking LAG forwarding (bond2 out of nbr0), heard, blocking again:
#      its rows go.
#   L4 a member taken out of PortChannel1 and put back: its own state in
#      between ("unknown": no LAG, no bridge port), the LAG's after; a report on
#      it is the LAG's again.
#   L5 l2mcd stopped and started as the install does it (the feature off and
#      on) with the LAGs up: the dump at start gives both states, and no row
#      names a LAG member or a port without link.
set -uo pipefail
VID=100; GROUP=239.1.2.3
A=Ethernet8; B=Ethernet12; H=Ethernet16          # the VS lane map: eth3, eth4, eth5
LA=PortChannel1; LB=PortChannel2                 # Ethernet20+24 (eth6, eth7), Ethernet28+32 (eth8, eth9)
GROUP2=239.1.2.4
OUT=$HOME/igmp-vs-test
PASS=0; FAIL=0
ok()  { echo "  ok    $*"; PASS=$((PASS + 1)); }
bad() { echo "  FAIL  $*"; FAIL=$((FAIL + 1)); }
ns()  { local n=$1; shift; sudo ip netns exec "$n" "$@"; }
# a bridge port's STP state as mstpd sets it: RTM_SETLINK, AF_BRIDGE,
# IFLA_PROTINFO { IFLA_BRPORT_STATE } (the SONiC host has no bridge(8))
state() {   # 3 forwarding, 4 blocking
  sudo python3 -c "
import socket, struct, sys
idx = socket.if_nametoindex(sys.argv[1]); st = int(sys.argv[2])
attr = struct.pack('HHB3x', 5, 1, st)                    # IFLA_BRPORT_STATE
prot = struct.pack('HH', 4 + len(attr), 12 | 0x8000) + attr  # IFLA_PROTINFO, nested
body = struct.pack('BxHiII', 7, 0, idx, 0, 0) + prot     # ifinfomsg, AF_BRIDGE
msg = struct.pack('IHHII', 16 + len(body), 19, 5, 1, 0) + body   # RTM_SETLINK, REQUEST|ACK
s = socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, socket.NETLINK_ROUTE); s.bind((0, 0)); s.send(msg)
err = struct.unpack('i', s.recv(4096)[16:20])[0]
sys.exit(0 if err == 0 else 'state %d on %s: error %d' % (st, sys.argv[1], err))" "$1" "$2"
}
brstate() { cat /sys/class/net/$1/brport/state; }           # BR_STATE_*
waitfor() { local t=$1; shift; for _ in $(seq 1 "$t"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
appl() { sonic-db-cli APPL_DB keys "$1" | grep -v '^$'; }

# IGMP frames: send <ns> <leg> query|report ; cap <ns> <ifname> <secs> <file> (a
# line per IGMP frame: src MAC, IGMP type, src IP; and whether the src is nbr0's)
PY=/tmp/vs-stp-igmp.py
write_py() {
  cat > $PY <<'EOF'
import socket, struct, sys, time
def csum(b):
    if len(b) % 2: b += b"\0"
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
def mac(ifn): return bytes.fromhex(open("/sys/class/net/%s/address" % ifn).read().strip().replace(":", ""))
cmd = sys.argv[1]
if cmd == "send":
    leg, kind, srcmac_if, vid, group = sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5]), sys.argv[6]
    if kind == "query":
        dst, typ, grp, sip = "224.0.0.1", 0x11, "0.0.0.0", "192.0.2.1"
    else:
        dst, typ, grp, sip = group, 0x16, group, "192.0.2.51"
    igmp = struct.pack("!BBH4s", typ, 100 if typ == 0x11 else 0, 0, socket.inet_aton(grp))
    igmp = igmp[:2] + struct.pack("!H", csum(igmp)) + igmp[4:]
    ra = b"\x94\x04\x00\x00"
    ip = struct.pack("!BBHHHBBH4s4s", 0x46, 0xc0, 24 + len(igmp), 0, 0, 1, 2, 0, socket.inet_aton(sip), socket.inet_aton(dst)) + ra
    ip = ip[:10] + struct.pack("!H", csum(ip)) + ip[12:]
    d = socket.inet_aton(dst)
    dmac = b"\x01\x00\x5e" + bytes([d[1] & 0x7f, d[2], d[3]])
    fr = dmac + mac(srcmac_if) + struct.pack("!HH", 0x8100, vid) + b"\x08\x00" + ip + igmp
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW); s.bind((leg, 0)); s.send(fr)
elif cmd == "cap":
    ifn, secs, path = sys.argv[2], float(sys.argv[3]), sys.argv[4]
    own = bytes.fromhex(sys.argv[5].replace(":", ""))
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3)); s.bind((ifn, 0)); s.settimeout(0.5)
    end, lines = time.time() + secs, []
    while time.time() < end:
        try: f, a = s.recvfrom(2048)
        except socket.timeout: continue
        if a[2] == socket.PACKET_OUTGOING: continue
        off = 14
        if f[12:14] == b"\x81\x00": off = 18
        if f[off-2:off] != b"\x08\x00" or f[off+9] != 2: continue
        ihl = (f[off] & 15) * 4
        lines.append("%s type=0x%02x src=%s %s" % (f[6:12].hex(":"), f[off+ihl], socket.inet_ntoa(f[off+12:off+16]), "OWN" if f[6:12] == own else "-"))
    open(path, "w").write("\n".join(lines) + ("\n" if lines else ""))
EOF
}
send() { ns nbr python3 $PY send "$1" "$2" nbr0 $VID "${3:-$GROUP}"; }
# l2mcd_ctl has the daemon write its dump to the caller's terminal, after the
# command returns: give it one, and keep it open a moment
ctl()  {
  local i out
  for i in 1 2 3 4 5; do
    out=$(script -qc "docker exec -t l2mcd sh -c 'l2mcd_ctl -c $1; sleep 2'" /dev/null | tr -d '\r')
    echo "$out" | grep -qE 'Interface|Recv-Stats' && { echo "$out"; return 0; }
  done
  echo "$out"; return 1
}
counter() { ctl 10 | grep -oE "(^|[ ,])$1:[0-9]+" | head -n 1 | cut -d: -f2; }
islag() { ip link show "$1" >/dev/null 2>&1; }
cap()  { ns "$1" python3 $PY cap "$2" "$3" "$4" "$(ns nbr cat /sys/class/net/nbr0/address)" & }
own()  { grep -c ' OWN$' "$1" 2>/dev/null || true; }
igmp() { grep -c . "$1" 2>/dev/null || true; }

stp_on() {
  # the kernel calls /usr/sbin/bridge-stp when STP starts: 0 for Bridge = user-space mode (as l2d's hook)
  if [ ! -x /usr/sbin/bridge-stp ]; then
    printf '#!/bin/sh\n[ "$1" = Bridge ] && exit 0\nexit 1\n' | sudo tee /usr/sbin/bridge-stp >/dev/null
    sudo chmod 755 /usr/sbin/bridge-stp; sudo touch /tmp/vs-stp-made-hook
  fi
  echo 1 | sudo tee /sys/class/net/Bridge/bridge/stp_state >/dev/null
  [ "$(cat /sys/class/net/Bridge/bridge/stp_state)" = 2 ] || { echo "Bridge not in user-space STP mode"; exit 2; }
  state $A 3; state $H 3; state $B 4 2>/dev/null || true   # a port without link stays disabled
  if islag $LA; then state $LA 3 2>/dev/null || true; state $LB 4 2>/dev/null || true; fi
}
# nbr0 floods no multicast between its legs, and its own IGMP snooping is off:
# with it on, nbr0 forwards a report to the leg it learned as a router port
# whatever the flood flag says (the first run of the build before 0019 looped
# h3's report that way through Ethernet12, about 1,700 frames a second)
nbr_quiet() {
  echo 0 | ns nbr tee /sys/class/net/nbr0/bridge/multicast_snooping >/dev/null
  for l in nbra nbrb bond1 bond2; do echo 0 | ns nbr tee /sys/class/net/$l/brport/multicast_flood >/dev/null 2>&1; done
}
# each run from nothing learned: snooping off and on again clears the VLAN's
# groups and router ports, in APPL_DB too (an l2mcd restart leaves the rows)
clean_rows() {
  sudo config igmp-snooping disable $VID; sleep 3
  sudo config igmp-snooping enable $VID; sudo config igmp-snooping version $VID 3
  if ! waitfor 15 bash -c "[ -z \"\$(sonic-db-cli APPL_DB keys 'L2MC_M*_TABLE:Vlan$VID:*')\" ]"; then
    # rows l2mcd no longer knows (left by a restart of it): deleted the way
    # orchagent expects, through a ProducerStateTable
    echo "  note: deleting rows l2mcd left: $(appl "L2MC_M*_TABLE:Vlan$VID:*" | tr '\n' ' ')"
    sudo python3 -c "
from swsscommon import swsscommon as sw
db = sw.DBConnector('APPL_DB', 0)
for t in ('L2MC_MEMBER_TABLE', 'L2MC_MROUTER_TABLE'):
    p = sw.ProducerStateTable(db, t)
    for k in sw.Table(db, t).getKeys():
        if k.startswith('Vlan$VID:'): p._del(k)"
    waitfor 15 bash -c "[ -z \"\$(sonic-db-cli APPL_DB keys 'L2MC_M*_TABLE:Vlan$VID:*')\" ]" ||
      { echo "rows left: $(appl "L2MC_M*_TABLE:Vlan$VID:*" | tr '\n' ' ')"; exit 2; }
  fi
  sleep 3
}
# STP off as l2d's teardown does it: the kernel leaves a user-space bridge's
# ports in the state they had when STP stops, so each is set forwarding after
stp_off() {
  echo 0 | sudo tee /sys/class/net/Bridge/bridge/stp_state >/dev/null
  for p in $A $B $H; do state $p 3 2>/dev/null; done
}

case "${1:-}" in
setup)
  made=0
  for p in "eth3 nbr nbra" "eth4 nbr nbrb" "eth5 h3 h3eth"; do
    set -- $p
    ip link show "$1" >/dev/null 2>&1 && continue
    made=1
    sudo ip netns add "$2" 2>/dev/null || true
    sudo ip link add "$1" type veth peer name "$3"
    sudo ip link set "$3" netns "$2"
    sudo ip link set "$1" up
    ns "$2" ip link set lo up
  done
  ns nbr ip link show nbr0 >/dev/null 2>&1 || ns nbr ip link add nbr0 type bridge stp_state 0
  ns nbr ip link set nbra master nbr0; ns nbr ip link set nbrb master nbr0
  # nbr0 bridges the legs (an L2 loop through the switch if Ethernet12 forwarded)
  # but floods no multicast between them: whatever IGMP arrives on a leg is the
  # switch's doing, and a frame l2mcd sends out of one leg does not re-enter
  # the other (where the build before 0019 would take it and flood it again)
  nbr_quiet
  ns nbr ip link set nbr0 up; ns nbr ip link set nbra up       # nbrb comes up once Ethernet12 blocks
  ns h3 ip link set h3eth up
  # the virtual switch binds a new ethN only when swss starts (systemd allows a few restarts in a row)
  [ $made = 1 ] && sudo systemctl restart swss
  waitfor 300 bash -c "show interfaces status $A,$H 2>/dev/null | grep -c ' up  *up ' | grep -qx 2" || { echo "ports not up"; exit 2; }
  for p in $A $B $H; do
    for a in $(sonic-db-cli CONFIG_DB keys "INTERFACE|$p|*" | cut -d'|' -f3); do sudo config interface ip remove $p "$a"; done
  done
  sonic-db-cli CONFIG_DB exists "VLAN|Vlan$VID" | grep -q 1 || sudo config vlan add $VID
  for p in $A $B $H; do
    sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan$VID|$p" | grep -q 1 || sudo config vlan member add $VID $p
  done
  [ "$(show feature status | awk '$1 == "l2mcd" {print $2}')" = enabled ] || sudo config feature state l2mcd enabled
  waitfor 180 bash -c 'docker exec l2mcd supervisorctl status l2mcd l2mcmgrd | grep -c RUNNING | grep -qx 2' || { echo "l2mcd not running"; exit 2; }
  sudo config igmp-snooping enable $VID
  sudo config igmp-snooping version $VID 3
  waitfor 60 bash -c "ip link show $B | grep -q 'master Bridge'" || { echo "$B not in Bridge"; exit 2; }
  # user-space STP before nbrb's link: the kernel then brings Ethernet12 up
  # blocking by itself (br_init_port), as on the DX010, and nothing moves it
  stp_on 2>/dev/null
  ns nbr ip link set nbrb up
  waitfor 120 bash -c "show interfaces status $B 2>/dev/null | grep -q ' up  *up '" || { echo "$B not up"; exit 2; }
  waitfor 30 bash -c "[ \$(cat /sys/class/net/$B/brport/state) = 4 ]" || { echo "$B not blocking"; exit 2; }
  ns h3 ip link add link h3eth name v$VID type vlan id $VID
  ns h3 ip addr add 192.0.2.13/24 dev v$VID; ns h3 ip link set v$VID up
  # nbr's queries are IGMPv2, which puts the VLAN in v2 compatibility; l2mcd then
  # ignores v3 reports, so h3 reports at v2
  ns h3 sysctl -qw net.ipv4.conf.v$VID.force_igmp_version=2
  write_py
  for p in $A $B $H; do echo "$p bridge port state $(brstate $p)"; done
  echo "setup done" ;;
run)
  L=${2:?label}; D=$OUT/stp-$L; mkdir -p "$D"; write_py
  ns nbr ip link set bond1 nomaster 2>/dev/null; ns nbr ip link set bond2 nomaster 2>/dev/null   # the LAGs' path, if set up
  ns nbr ip link set nbra master nbr0 2>/dev/null; ns nbr ip link set nbrb master nbr0 2>/dev/null; nbr_quiet; stp_on; sleep 2
  ns nbr ip link set nbrb up
  ns h3 sysctl -qw net.ipv4.conf.v$VID.force_igmp_version=2
  clean_rows
  sudo dmesg -C
  docker exec l2mcd sha256sum /usr/bin/l2mcd > "$D/l2mcd.sha256"
  echo "== $L: l2mcd $(cut -c1-12 "$D/l2mcd.sha256"); $A forwarding, $B blocking, $H forwarding"
  for p in $A $B $H; do echo "$p $(brstate $p)"; done > "$D/bridge-port-state.txt"
  [ "$(brstate $A)$(brstate $B)$(brstate $H)" = 343 ] || { echo "bridge port states $(tr '\n' ' ' < "$D/bridge-port-state.txt"): not 3 4 3"; exit 2; }

  echo "== R: nbr's query and report arrive on blocking $B"
  cap nbr nbra 8 "$D/R-nbra.txt"; cap h3 h3eth 8 "$D/R-h3.txt"; sleep 1
  send nbrb query; sleep 1; send nbrb report; wait
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/R-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/R-member.txt"
  grep -qE ":$B:V4\$" "$D/R-mrouter.txt" && bad "$B became a router port" || ok "$B is no router port"
  grep -q ":$B\$" "$D/R-member.txt" && bad "$B became a member of $GROUP" || ok "$B is no member"
  n=$(own "$D/R-nbra.txt"); [ "$n" = 0 ] && ok "nothing of nbr's came back out of $A" || bad "$n of nbr's own IGMP frames came back out of $A"
  n=$(igmp "$D/R-h3.txt");  [ "$n" = 0 ] && ok "nothing from $B forwarded to $H" || bad "$n IGMP frames from $B forwarded to $H"

  echo "== T: nbr queries on forwarding $A, h3 joins"
  cap nbr nbrb 14 "$D/T-nbrb.txt"; cap nbr nbra 14 "$D/T-nbra.txt"; cap h3 h3eth 6 "$D/T-h3.txt"; sleep 1
  send nbra query; sleep 4
  ns h3 python3 -c "
import socket, struct, time
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, struct.pack('4s4s', socket.inet_aton('$GROUP'), socket.inet_aton('192.0.2.13')))
time.sleep(8)" &
  sleep 5   # while h3 is joined (its leave at the end removes the membership)
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/T-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/T-member.txt"
  wait
  n=$(igmp "$D/T-nbrb.txt"); [ "$n" = 0 ] && ok "nothing left $B" || bad "$n IGMP frames left $B ($(own "$D/T-nbrb.txt") of them nbr's own)"
  grep -qE ":$A:V4\$" "$D/T-mrouter.txt" && ok "$A is a router port (the control)" || bad "$A is no router port"
  grep -q "$GROUP:$H\$" "$D/T-member.txt" && ok "h3's join learned on $H (the control)" || bad "h3's join not learned"
  grep -q 'type=0x11 src=192.0.2.1 ' "$D/T-h3.txt" && ok "h3 saw nbr's query (the control)" || bad "h3 saw no query"
  grep -q 'src=192.0.2.13 ' "$D/T-nbra.txt" && ok "nbra saw h3's report (the control)" || bad "nbra saw no report from h3"

  # nbr0's kernel lines while Ethernet12 blocked (R and T); L and O forward on purpose
  sudo dmesg | grep -i 'own address' > "$D/RT-nbr0-own-address.txt"
  n=$(grep -c . "$D/RT-nbr0-own-address.txt"); [ "$n" = 0 ] && ok "nbr0 saw no frame of its own come back" || bad "nbr0 saw its own address come back $n time(s)"
  echo "== L: $B forwarding (nbrb out of nbr0), heard, then blocking"
  ns nbr ip link set nbrb nomaster; state $B 3; sleep 2
  send nbrb query; sleep 1; send nbrb report; sleep 3
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L-before-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L-before-member.txt"
  if grep -qE ":$B:V4\$" "$D/L-before-mrouter.txt" && grep -q ":$B\$" "$D/L-before-member.txt"; then
    ok "forwarding, $B is a router port and a member"
    state $B 4; sleep 3
    appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L-after-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L-after-member.txt"
    grep -qE ":$B:V4\$" "$D/L-after-mrouter.txt" && bad "blocking, $B is still a router port" || ok "blocking, $B's router-port row is gone"
    grep -q ":$B\$" "$D/L-after-member.txt" && bad "blocking, $B is still a member" || ok "blocking, $B's member row is gone"
  else
    bad "forwarding $B did not become a router port and a member"
  fi

  echo "== O: the bridge's STP off (every port forwarding), nbrb still out of nbr0"
  stp_off; sleep 2
  cap h3 h3eth 6 "$D/O-h3.txt"; cap nbr nbrb 6 "$D/O-nbrb.txt"; sleep 1
  send nbra query; wait
  grep -q 'type=0x11 src=192.0.2.1 ' "$D/O-h3.txt" && ok "h3 saw nbr's query" || bad "h3 saw no query"
  grep -q 'type=0x11 src=192.0.2.1 ' "$D/O-nbrb.txt" && ok "and so did $B" || bad "$B saw no query"
  send nbrb report; sleep 3
  appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/O-member.txt"
  grep -q "$GROUP:$B\$" "$D/O-member.txt" && ok "$B's report learned" || bad "$B's report not learned"
  sudo dmesg | grep -i 'own address' > "$D/nbr0-own-address.txt"   # all four phases
  docker exec l2mcd l2mcd_ctl -c 10 > "$D/l2mcd-ctl-c10.txt" 2>&1 || true
  echo "nbr0's kernel saw its own address come back: $(grep -c . "$D/nbr0-own-address.txt") line(s) in all, L and O (forwarding) included"
  stp_on; ns nbr ip link set nbrb master nbr0; nbr_quiet
  echo; echo "vs-stp-test $L: $PASS ok, $FAIL failed; outputs in $D"
  exit $(( FAIL > 0 )) ;;
setup-lag)
  made=0
  for p in "eth6 nbrc" "eth7 nbrd" "eth8 nbre" "eth9 nbrf"; do
    set -- $p
    ip link show "$1" >/dev/null 2>&1 && continue
    made=1
    sudo ip link add "$1" type veth peer name "$2"
    sudo ip link set "$2" netns nbr
    sudo ip link set "$1" up
  done
  for b in "bond1 nbrc nbrd" "bond2 nbre nbrf"; do
    set -- $b
    ns nbr ip link show $1 >/dev/null 2>&1 || ns nbr ip link add $1 type bond mode 802.3ad lacp_rate fast miimon 100
    ns nbr ip link set $2 down; ns nbr ip link set $2 master $1
    ns nbr ip link set $3 down; ns nbr ip link set $3 master $1
    ns nbr ip link set $1 up
  done
  ns nbr ip link set nbra nomaster; ns nbr ip link set nbrb nomaster    # no second path through nbr0
  ns nbr ip link set bond1 master nbr0                                # bond2 joins once PortChannel2 blocks
  [ $made = 1 ] && sudo systemctl restart swss
  waitfor 300 bash -c "docker exec teamd true" || { echo "teamd not running"; exit 2; }
  waitfor 300 bash -c "show interfaces status Ethernet20,Ethernet24,Ethernet28,Ethernet32 2>/dev/null | grep -c ' up  *up ' | grep -qx 4" || { echo "LAG member ports not up"; exit 2; }
  for p in Ethernet20 Ethernet24 Ethernet28 Ethernet32; do
    for a in $(sonic-db-cli CONFIG_DB keys "INTERFACE|$p|*" | cut -d'|' -f3); do sudo config interface ip remove $p "$a"; done
  done
  for pc in "$LA Ethernet20 Ethernet24" "$LB Ethernet28 Ethernet32"; do
    set -- $pc
    sonic-db-cli CONFIG_DB exists "PORTCHANNEL|$1" | grep -q 1 || sudo config portchannel add $1
    for m in $2 $3; do
      sonic-db-cli CONFIG_DB exists "PORTCHANNEL_MEMBER|$1|$m" | grep -q 1 || sudo config portchannel member add $1 $m
    done
    sonic-db-cli CONFIG_DB exists "VLAN_MEMBER|Vlan$VID|$1" | grep -q 1 || sudo config vlan member add $VID $1
  done
  waitfor 120 bash -c "ip link show $LA | grep -q 'master Bridge' && ip link show $LB | grep -q 'master Bridge'" || { echo "PortChannels not in Bridge"; exit 2; }
  waitfor 120 bash -c "[ \$(cat /sys/class/net/$LA/carrier 2>/dev/null) = 1 ] && [ \$(cat /sys/class/net/$LB/carrier 2>/dev/null) = 1 ]" || { echo "PortChannels have no carrier (LACP)"; exit 2; }
  # user-space STP is on (setup): both came up blocking by themselves
  stp_on
  waitfor 10 bash -c "[ \$(cat /sys/class/net/$LB/brport/state) = 4 ] && [ \$(cat /sys/class/net/$LA/brport/state) = 3 ]" || { echo "LAG states not 3/4"; exit 2; }
  ns nbr ip link set bond2 master nbr0; nbr_quiet
  for p in $LA $LB; do echo "$p bridge port state $(brstate $p), members: $(ls /sys/class/net/$p/ | grep -o 'lower_Ethernet[0-9]*' | tr '\n' ' ')"; done
  echo "setup-lag done" ;;
run-lag)
  L=${2:?label}; D=$OUT/lag-$L; mkdir -p "$D"; write_py
  ns nbr ip link set nbra nomaster 2>/dev/null; ns nbr ip link set nbrb nomaster 2>/dev/null
  ns nbr ip link set bond1 master nbr0 2>/dev/null; ns nbr ip link set bond2 master nbr0 2>/dev/null; nbr_quiet; stp_on; sleep 2
  ns h3 sysctl -qw net.ipv4.conf.v$VID.force_igmp_version=2
  clean_rows
  docker exec l2mcd sha256sum /usr/bin/l2mcd > "$D/l2mcd.sha256"
  for p in $LA $LB $H; do echo "$p $(brstate $p)"; done > "$D/bridge-port-state.txt"
  [ "$(brstate $LA)$(brstate $LB)" = 34 ] || { echo "LAG states $(tr '\n' ' ' < "$D/bridge-port-state.txt"): not 3 4"; exit 2; }
  stpcols=0; ctl 2 | grep -q 'Link STP' && stpcols=1
  echo "== $L: l2mcd $(cut -c1-12 "$D/l2mcd.sha256"); $LA forwarding, $LB blocking"

  echo "== L1: the forwarding LAG"
  cap nbr bond1 14 "$D/L1-bond1.txt"; cap nbr bond2 14 "$D/L1-bond2.txt"; cap h3 h3eth 6 "$D/L1-h3.txt"; sleep 1
  send nbrc query; sleep 4
  ns h3 python3 -c "
import socket, struct, time
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, struct.pack('4s4s', socket.inet_aton('$GROUP'), socket.inet_aton('192.0.2.13')))
time.sleep(8)" &
  sleep 5
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L1-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L1-member.txt"
  ctl 2 > "$D/L1-ctl2.txt"
  wait
  grep -qE ":$LA:V4\$" "$D/L1-mrouter.txt" && ok "a query heard on Ethernet20 makes $LA a router port" || bad "$LA is no router port"
  grep -qE ":Ethernet(20|24|28|32)(:V4)?\$" "$D/L1-mrouter.txt" "$D/L1-member.txt" && bad "a row names a LAG member" || ok "no row names a LAG member"
  grep -q 'src=192.0.2.13 ' "$D/L1-bond1.txt" && ok "h3's report goes out of $LA" || bad "h3's report did not reach bond1"
  n=$(igmp "$D/L1-bond2.txt"); [ "$n" = 0 ] && ok "nothing left blocking $LB" || bad "$n IGMP frames left blocking $LB"
  if [ $stpcols = 1 ]; then
    grep -E "^ *Ethernet(20|24) " "$D/L1-ctl2.txt" | grep -c 'UP .*(LAG)' | grep -qx 2 && ok "l2mcd_ctl: Ethernet20, Ethernet24 UP (LAG)" || bad "members not UP (LAG): $(grep -E '^ *Ethernet(20|24) ' "$D/L1-ctl2.txt" | tr -s ' ' | tr '\n' '|')"
    grep -E "^ *$LA " "$D/L1-ctl2.txt" | grep -q 'UP .*forwarding' && ok "l2mcd_ctl: $LA UP forwarding" || bad "$LA: $(grep -E "^ *$LA " "$D/L1-ctl2.txt" | tr -s ' ')"
    grep -E "^ *$LB " "$D/L1-ctl2.txt" | grep -q 'DOWN .*blocking' && ok "l2mcd_ctl: $LB DOWN blocking" || bad "$LB: $(grep -E "^ *$LB " "$D/L1-ctl2.txt" | tr -s ' ')"
  else
    echo "  n/a   l2mcd_ctl has no link and STP columns (before 0019)"
  fi

  echo "== L2: the blocking LAG hears a query and a report on its member"
  nf0=$(counter not-fwd)
  cap nbr bond1 8 "$D/L2-bond1.txt"; cap h3 h3eth 8 "$D/L2-h3.txt"; sleep 1
  send nbre query; sleep 1; send nbre report; wait
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L2-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L2-member.txt"
  grep -qE ":($LB|Ethernet28|Ethernet32)(:V4)?\$" "$D/L2-mrouter.txt" "$D/L2-member.txt" && bad "a row names $LB or its member" || ok "no router port, no member on $LB or its members"
  n=$(own "$D/L2-bond1.txt"); [ "$n" = 0 ] && ok "nothing of nbr's came back out of $LA" || bad "$n of nbr's own frames came back out of $LA"
  n=$(igmp "$D/L2-h3.txt"); [ "$n" = 0 ] && ok "nothing from $LB forwarded to $H" || bad "$n IGMP frames from $LB forwarded to $H"
  if [ $stpcols = 1 ]; then
    nf1=$(counter not-fwd); [ $((nf1 - nf0)) -ge 2 ] && ok "not-fwd counted them ($nf0 -> $nf1)" || bad "not-fwd $nf0 -> $nf1"
  fi

  echo "== L3: $LB forwarding (bond2 out of nbr0), heard, then blocking"
  ns nbr ip link set bond2 nomaster; state $LB 3; sleep 2
  send nbre query; sleep 1; send nbre report; sleep 3
  appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L3-before-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L3-before-member.txt"
  if grep -qE ":$LB:V4\$" "$D/L3-before-mrouter.txt" && grep -qE ":$LB\$" "$D/L3-before-member.txt"; then
    ok "forwarding, $LB is a router port and a member"
    state $LB 4; sleep 3
    appl "L2MC_MROUTER_TABLE:Vlan$VID:*" > "$D/L3-after-mrouter.txt"; appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L3-after-member.txt"
    grep -qE ":$LB:V4\$" "$D/L3-after-mrouter.txt" && bad "blocking, $LB is still a router port" || ok "blocking, $LB's router-port row is gone"
    grep -qE ":$LB\$" "$D/L3-after-member.txt" && bad "blocking, $LB is still a member" || ok "blocking, $LB's member row is gone"
  else
    bad "forwarding $LB did not become a router port and a member"
  fi
  state $LB 4; ns nbr ip link set bond2 master nbr0; nbr_quiet

  echo "== L4: Ethernet24 out of $LA and back"
  sudo config portchannel member del $LA Ethernet24; sleep 5
  ctl 2 > "$D/L4-out-ctl2.txt"
  send nbrd report $GROUP2; sleep 3
  appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L4-out-member.txt"
  grep -q "$GROUP2" "$D/L4-out-member.txt" && bad "out of the LAG, Ethernet24's report made a member" || ok "out of the LAG (no VLAN), Ethernet24's report makes nothing"
  if [ $stpcols = 1 ]; then
    l=$(grep -E "^ *Ethernet24 " "$D/L4-out-ctl2.txt")
    if [ -z "$l" ]; then bad "no Ethernet24 line in l2mcd_ctl -c 2"
    elif echo "$l" | grep -q '(LAG)'; then bad "out of the LAG, Ethernet24 still reads as a LAG member: $(echo "$l" | tr -s ' ')"
    else ok "out of the LAG, Ethernet24 follows its own netdev: $(echo "$l" | tr -s ' ')"; fi
  fi
  sudo config portchannel member add $LA Ethernet24
  waitfor 60 bash -c "docker exec teamd teamdctl $LA state dump | python3 -c 'import json, sys; sys.exit(0 if json.load(sys.stdin)[\"ports\"][\"Ethernet24\"][\"runner\"][\"selected\"] else 1)'" || bad "Ethernet24 not selected in $LA again"
  sleep 5
  ctl 2 > "$D/L4-back-ctl2.txt"
  send nbrd report $GROUP2; sleep 3
  appl "L2MC_MEMBER_TABLE:Vlan$VID:*" > "$D/L4-back-member.txt"
  grep -qE "$GROUP2:$LA\$" "$D/L4-back-member.txt" && ok "back in the LAG, Ethernet24's report makes $LA a member" || bad "back in the LAG, no $LA member for $GROUP2"
  grep -qE "$GROUP2:Ethernet24\$" "$D/L4-back-member.txt" && bad "a row names Ethernet24" || ok "no row names Ethernet24"
  if [ $stpcols = 1 ]; then
    grep -E "^ *Ethernet24 " "$D/L4-back-ctl2.txt" | grep -q 'UP .*(LAG)' && ok "back in the LAG, Ethernet24 UP (LAG)" || bad "Ethernet24: $(grep -E '^ *Ethernet24 ' "$D/L4-back-ctl2.txt" | tr -s ' ')"
  fi

  echo "== L5: the feature off and on (the install's restart) with the LAGs up"
  t5=$(date +%s)
  sudo config feature state l2mcd disabled
  waitfor 60 bash -c "! docker ps --format '{{.Names}}' | grep -qx l2mcd" || bad "the l2mcd container did not stop"
  appl "L2MC_M*_TABLE:Vlan$VID:*" > "$D/L5-off-rows.txt"
  [ -s "$D/L5-off-rows.txt" ] && bad "rows left with the feature off: $(tr '\n' ' ' < "$D/L5-off-rows.txt")" || ok "the feature off clears every row"
  sudo config feature state l2mcd enabled
  waitfor 120 bash -c 'docker exec l2mcd supervisorctl status l2mcd l2mcmgrd | grep -c RUNNING | grep -qx 2' || bad "l2mcd did not start"
  sleep 15
  docker exec l2mcd sha256sum /usr/bin/l2mcd > "$D/L5-l2mcd.sha256"
  cmp -s <(cut -d' ' -f1 "$D/l2mcd.sha256") <(cut -d' ' -f1 "$D/L5-l2mcd.sha256") && ok "the same l2mcd after the restart" || bad "the binary changed with the restart"
  ctl 2 > "$D/L5-ctl2.txt"
  # l2mcd logs to the host's /var/log/l2mcd.log: only a line logged since this
  # phase began is this start's (a build before 0019 logs none, and an earlier
  # run's line must not stand in for it)
  sudo grep -h "bridge port states read" /var/log/l2mcd.log 2>/dev/null | while read -r y m d t rest; do
    [ "$(date -d "$m $d $y $t" +%s 2>/dev/null || echo 0)" -ge "$t5" ] && echo "$y $m $d $t $rest"
  done | tail -n 1 > "$D/L5-dump-line.txt"
  if [ $stpcols = 1 ]; then
    [ -s "$D/L5-dump-line.txt" ] && ok "the start-up dump: $(grep -o 'l2mcd_brport_resync.*' "$D/L5-dump-line.txt")" || bad "no dump line from this start in /var/log/l2mcd.log"
    grep -E "^ *$LA " "$D/L5-ctl2.txt" | grep -q 'UP .*forwarding' && ok "after the restart, $LA UP forwarding" || bad "$LA: $(grep -E "^ *$LA " "$D/L5-ctl2.txt" | tr -s ' ')"
    grep -E "^ *$LB " "$D/L5-ctl2.txt" | grep -q 'DOWN .*blocking' && ok "after the restart, $LB DOWN blocking" || bad "$LB: $(grep -E "^ *$LB " "$D/L5-ctl2.txt" | tr -s ' ')"
  fi
  send nbrc query; sleep 1; send nbre query; sleep 3
  appl "L2MC_M*_TABLE:Vlan$VID:*" > "$D/L5-rows.txt"
  grep -qE ":$LA:V4\$" "$D/L5-rows.txt" && ok "after the restart, a query on Ethernet20 makes $LA a router port" || bad "after the restart, $LA is no router port"
  grep -qE ":$LB(:V4)?\$" "$D/L5-rows.txt" && bad "after the restart, $LB is in a row" || ok "after the restart, $LB is in no row"
  down=$(for p in $(appl "L2MC_M*_TABLE:Vlan$VID:*" | sed -E 's/.*:(Ethernet[0-9]+|PortChannel[0-9]+)(:V4)?$/\1/' | sort -u); do
           [ "$(cat /sys/class/net/$p/carrier 2>/dev/null)" = 1 ] || echo "$p(no link)"; ls -d /sys/class/net/$p/master >/dev/null 2>&1 && [ "$(basename "$(readlink /sys/class/net/$p/master)")" != Bridge ] && echo "$p(LAG member)"; done)
  [ -z "$down" ] && ok "no row names a LAG member or a port without link" || bad "rows name: $down"
  ns nbr ip link set nbra master nbr0; ns nbr ip link set nbrb master nbr0; nbr_quiet
  echo; echo "vs-stp-test LAG $L: $PASS ok, $FAIL failed; outputs in $D"
  exit $(( FAIL > 0 )) ;;
teardown)
  ns nbr ip link set nbrb down 2>/dev/null; stp_off
  for p in nbr h3; do sudo ip netns del $p 2>/dev/null; done
  sudo config igmp-snooping disable $VID
  for p in $A $B $H; do sudo config vlan member del $VID $p; done
  sudo config vlan del $VID
  [ -e /tmp/vs-stp-made-hook ] && sudo rm -f /usr/sbin/bridge-stp /tmp/vs-stp-made-hook
  echo "removed (the ports' routed addresses are not put back: config reload restores the saved config)" ;;
*) echo "usage: $0 setup | run <label> | setup-lag | run-lag <label> | teardown"; exit 2 ;;
esac
