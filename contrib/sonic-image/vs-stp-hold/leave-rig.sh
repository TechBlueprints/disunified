#!/usr/bin/env bash
# leave-rig.sh setup | boot | farend | asic | bpdu <nbr> [count] | teardown
#
# disunified docs/drivers/sonic.md 11.47: the leave on a lab VS. Three far
# ends, each a veth peer of a front-panel port's host link, made before syncd
# starts (the VS's SAI binds a port to its ethN when it creates it), so those
# ports have link (oper up) and the leave has something to take down:
#
#   Ethernet0  (eth1) ---- nbr1
#   Ethernet8  (eth3) ---- nbr3
#   Ethernet20 (eth6) ---- nbr6
#
# `farend` (a unit from the boot on) logs every carrier change of the far
# ends with the time (/host/rig-leave/farend.log): whether a far end saw its
# link drop, and when, against the switch's syslog. `asic` (a unit too) logs
# every 0.2 s how many ports ASIC_DB has admin up and down, how many APPL_DB
# has oper up, and syncd's pid (/host/rig-leave/asic.log). Both units are
# ordered before swss and syncd, so a shutdown stops them after those (the
# leave unit's stop is seen), and setup makes the journal persistent, so a
# shutdown's last lines are still there after it (journalctl -b -1; syslog
# stops too early to hold them). `bpdu nbr3` sends an
# RSTP BPDU from the far end, to trip BPDU guard on its port (a hold that a
# leave's end must leave down). Run on the VS as admin; nothing leaves the VM.
set -uo pipefail
RIG=/host/rig-leave
PAIRS="eth1:nbr1 eth3:nbr3 eth6:nbr6"
case "${1:-}" in
setup)
  sudo mkdir -p $RIG && sudo cp "$0" $RIG/leave-rig.sh && sudo chmod 755 $RIG/leave-rig.sh
  sudo tee /etc/systemd/system/leave-rig.service >/dev/null <<EOF
[Unit]
Description=leave rig: the far ends' links before swss and syncd
Before=swss.service syncd.service
After=local-fs.target
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$RIG/leave-rig.sh boot
[Install]
WantedBy=multi-user.target
EOF
  sudo tee /etc/systemd/system/leave-farend.service >/dev/null <<EOF
[Unit]
Description=leave rig: the far ends' carrier, logged
After=leave-rig.service
Before=swss.service syncd.service
[Service]
ExecStart=$RIG/leave-rig.sh farend
[Install]
WantedBy=multi-user.target
EOF
  sudo tee /etc/systemd/system/leave-asic.service >/dev/null <<EOF
[Unit]
Description=leave rig: ASIC_DB's port admin states, logged
After=database.service
Before=swss.service syncd.service
[Service]
ExecStart=$RIG/leave-rig.sh asic
[Install]
WantedBy=multi-user.target
EOF
  sudo mkdir -p /var/log/journal /etc/systemd/journald.conf.d
  printf '[Journal]\nStorage=persistent\n' | sudo tee /etc/systemd/journald.conf.d/zz-leave-rig.conf >/dev/null
  sudo systemctl restart systemd-journald
  sudo systemctl daemon-reload
  sudo systemctl enable leave-rig leave-farend leave-asic
  ;;
boot)
  for p in $PAIRS; do
    a=${p%%:*} b=${p##*:}
    ip link show "$a" >/dev/null 2>&1 || ip link add "$a" type veth peer name "$b"
    ip link set "$a" up
    ip link set "$b" up
  done
  ;;
farend)
  mkdir -p $RIG
  echo "$(date -u '+%F %T.%N') farend start: $(for p in $PAIRS; do b=${p##*:}; printf '%s=%s ' $b $(cat /sys/class/net/$b/carrier 2>/dev/null); done)" >> $RIG/farend.log
  stdbuf -oL ip -ts monitor link 2>&1 | stdbuf -oL grep -E 'nbr[0-9]+' | while read -r l; do
    echo "$(date -u '+%F %T.%N') $l" >> $RIG/farend.log
  done
  ;;
asic)
  mkdir -p $RIG
  while true; do
    a=$(sonic-db-cli ASIC_DB eval "local n,f=0,0 for _,k in ipairs(redis.call('keys','ASIC_STATE:SAI_OBJECT_TYPE_PORT:*')) do local v=redis.call('hget',k,'SAI_PORT_ATTR_ADMIN_STATE') if v=='true' then n=n+1 elseif v=='false' then f=f+1 end end return n..' '..f" 0 2>&1)
    o=$(sonic-db-cli APPL_DB eval "local n=0 for _,k in ipairs(redis.call('keys','PORT_TABLE:Ethernet*')) do if redis.call('hget',k,'oper_status')=='up' then n=n+1 end end return n" 0 2>&1)
    echo "$(date -u '+%F %T.%N') admin_up_down=$a oper_up=$o syncd=$(pgrep -x syncd | head -n 1)" >> $RIG/asic.log
    sleep 0.2
  done
  ;;
bpdu)
  # an RSTP BPDU (802.1D LLC, protocol 0, version 2, type 0x02) from the far end
  sudo python3 - "$2" "${3:-3}" <<'EOF'
import socket, struct, sys, time
dev, n = sys.argv[1], int(sys.argv[2])
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
s.bind((dev, 0))
src = bytes.fromhex("020000000099")
bpdu = struct.pack("!HBBB", 0, 2, 2, 0x3c) + bytes.fromhex("8000" + "020000000099") + struct.pack("!I", 0) + \
    bytes.fromhex("8000" + "020000000099") + struct.pack("!HHHHHB", 0x8001, 0, 20 * 256, 2 * 256, 15 * 256, 0)
llc = bytes([0x42, 0x42, 0x03]) + bpdu
frame = bytes.fromhex("0180c2000000") + src + struct.pack("!H", len(llc)) + llc
for _ in range(n):
    s.send(frame + bytes(max(0, 60 - len(frame))))
    time.sleep(0.5)
EOF
  ;;
teardown)
  sudo systemctl disable --now leave-asic leave-farend leave-rig
  sudo rm -f /etc/systemd/system/leave-rig.service /etc/systemd/system/leave-farend.service /etc/systemd/system/leave-asic.service
  sudo rm -f /etc/systemd/journald.conf.d/zz-leave-rig.conf
  sudo systemctl daemon-reload
  sudo systemctl restart systemd-journald
  for p in $PAIRS; do sudo ip link del "${p%%:*}" 2>/dev/null; done
  ;;
*)
  echo "usage: $0 setup | boot | farend | asic | bpdu <nbr> [count] | teardown" >&2
  exit 2
  ;;
esac
