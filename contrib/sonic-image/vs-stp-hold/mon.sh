#!/usr/bin/env bash
# mon.sh start <label> | stop: a Redis MONITOR of the database container, kept to the
# writes parse_hold.py reads (VLAN, STP, the hold row), in ~/hold-test/<label>.monitor.
set -u
OUT=$HOME/hold-test; mkdir -p "$OUT"
case "$1" in
start)
  # what was published before the capture starts, as MONITOR lines parse_hold.py reads
  t=$(date +%s.%N)
  h=$(sonic-db-cli STATE_DB HGET 'STP_TABLE|GLOBAL' hold_instance)
  [ -n "$h" ] && echo "$t [6 mon.sh] \"HSET\" \"STP_TABLE|GLOBAL\" \"hold_instance\" \"$h\"" > "$OUT/$2.monitor"
  for o in $(sonic-db-cli ASIC_DB HGETALL COLDVIDS | grep -o "'oid:[0-9a-fx]*': 'SAI_OBJECT_TYPE_STP'" | cut -d"'" -f2); do
    echo "$t [1 mon.sh] \"HSET\" \"COLDVIDS\" \"$o\" \"SAI_OBJECT_TYPE_STP\"" >> "$OUT/$2.monitor"
  done
  for k in $(sonic-db-cli ASIC_DB KEYS 'ASIC_STATE:SAI_OBJECT_TYPE_VLAN:*'); do   # the VLANs there already
    v=$(sonic-db-cli ASIC_DB HGET "$k" SAI_VLAN_ATTR_VLAN_ID); i=$(sonic-db-cli ASIC_DB HGET "$k" SAI_VLAN_ATTR_STP_INSTANCE)
    [ -n "$v" ] && echo "$t [1 mon.sh] \"HSET\" \"$k\" \"SAI_VLAN_ATTR_VLAN_ID\" \"$v\"${i:+ \"SAI_VLAN_ATTR_STP_INSTANCE\" \"$i\"}" >> "$OUT/$2.monitor"
  done
  setsid nohup sh -c "docker exec database redis-cli monitor | grep -a --line-buffered -E 'VLAN|STP|COLDVIDS' >> $OUT/$2.monitor" > /dev/null 2>&1 < /dev/null &
  sleep 1; echo "monitor $2 started" ;;
stop)
  # by pid inside the container: a killed pipeline leaves it running (internal/drivers/sonic/CLAUDE.md)
  docker exec database sh -c 'for p in $(pgrep -f "redis-cli monitor"); do kill $p; done'
  sleep 1; wc -l "$OUT"/*.monitor | tail -n 5 ;;
esac
