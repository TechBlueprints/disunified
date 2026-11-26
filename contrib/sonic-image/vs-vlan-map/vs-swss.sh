#!/usr/bin/env bash
# vs-swss.sh <label>: a swss restart under a MONITOR of the Redis server, reduced to the VLAN and STP writes
set -u
label=$1
OUT=$HOME/vlan-map-test; mkdir -p $OUT
setsid nohup sh -c "docker exec database redis-cli -n 1 monitor | grep -a -E 'VLAN|STP|Bridge' > $OUT/$label.monitor" > /dev/null 2>&1 < /dev/null &
sleep 1
date +%s.%N > $OUT/$label.t0
sudo systemctl restart swss
sleep 90
docker exec database sh -c 'kill $(pgrep -f "[r]edis-cli -n 1 monitor")'
sleep 1
sudo grep -a "disunified-l2d\[" /var/log/syslog | tail -n 12 > $OUT/$label.l2dlog
wc -l $OUT/$label.monitor
