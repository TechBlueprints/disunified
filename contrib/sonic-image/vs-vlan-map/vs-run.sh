#!/usr/bin/env bash
# vs-run.sh <label> old|new <vid>: one runtime VLAN under a MONITOR of ASIC_DB
set -u
label=$1 order=$2 vid=$3 port=${4:-Ethernet8}
OUT=$HOME/vlan-map-test; mkdir -p $OUT
setsid nohup docker exec database redis-cli -n 1 monitor > $OUT/$label.monitor 2>&1 < /dev/null &
sleep 1
date +%s.%N > $OUT/$label.t0
if [ "$order" = old ]; then
  sudo config vlan add $vid
  sudo config vlan member add $vid $port
else
  sudo config vlan add $vid
  sed "s/3003/$vid/g; s/Ethernet8/$port/" $HOME/new-order-3003.batch | bash -s
fi
date +%s.%N > $OUT/$label.t1
sleep 8
docker exec database sh -c 'kill $(pgrep -f "[r]edis-cli -n 1 monitor")'
sleep 1
sudo config vlan member del $vid $port
sudo config vlan del $vid
wc -l $OUT/$label.monitor
