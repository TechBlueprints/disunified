#!/bin/bash
# Lab only (the VS): coppmgr's handling of the DHCP copy group, old order vs the seating.
# Run as root, with the l2d.py under test copied to /tmp/l2d-new.py (docs/drivers/sonic.md 11.42.4, 11.42.5).
# Stops the bridge and l2d first so nothing rewrites the rows; start them again after.
snap() {
  echo "-- $1 ($(date -u +%T))"
  for g in queue3_group1 dui_dhcp; do
    echo "CONFIG $g: $(sonic-db-cli CONFIG_DB hgetall "COPP_GROUP|$g")"
    echo "APPL $g: $(sonic-db-cli APPL_DB hgetall "COPP_TABLE:$g")"
  done
  echo "CONFIG trap:    $(sonic-db-cli CONFIG_DB hgetall 'COPP_TRAP|dhcp_relay')"
  echo "STATE dhcp:     $(sonic-db-cli STATE_DB hgetall 'COPP_TRAP_TABLE|dhcp')"
  for k in $(sonic-db-cli ASIC_DB keys 'ASIC_STATE:SAI_OBJECT_TYPE_HOSTIF_TRAP:*'); do
    t=$(sonic-db-cli ASIC_DB hget "$k" SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE)
    case "$t" in *DHCP*|*LLDP*|*UDLD*) echo "ASIC trap:      $t $(sonic-db-cli ASIC_DB hget "$k" SAI_HOSTIF_TRAP_ATTR_PACKET_ACTION)";; esac
  done
}
systemctl stop disunified disunified-l2d
snap "start: the earlier l2d's rows"
since=$(date '+%Y-%m-%d %H:%M:%S')
echo "== A: the order and the group name of the 2026-12-05 deploy (group, then trap, no wait)"
python3 - <<'PY'
from swsscommon import swsscommon as sw
cfg = sw.DBConnector("CONFIG_DB", 0)
sw.Table(cfg, "COPP_GROUP").set("queue3_group1", sw.FieldValuePairs([("cbs","600"),("cir","600"),("meter_type","packets"),("mode","sr_tcm"),("queue","3"),("red_action","drop"),("trap_action","copy"),("trap_priority","3")]))
sw.Table(cfg, "COPP_TRAP").set("dhcp_relay", sw.FieldValuePairs([("always_enabled","true"),("trap_ids","dhcp"),("trap_group","queue3_group1")]))
PY
sleep 6
snap "A after 6 s"
grep -a -E "coppmgrd|orchagent" /var/log/syslog | awk -v s="$since" '$0 >= "" ' | grep -a -i -E "copp|trap|meta_generic" | tail -n 12 | cut -c1-220
echo "== B: this build's DhcpRate on the state A left (synchronous_mode set in CONFIG_DB for its check only)"
had=$(sonic-db-cli CONFIG_DB hget 'DEVICE_METADATA|localhost' synchronous_mode)
sonic-db-cli CONFIG_DB hset 'DEVICE_METADATA|localhost' synchronous_mode enable >/dev/null
python3 - <<'PY'
import importlib.util, time
spec = importlib.util.spec_from_file_location("l2dnew", "/tmp/l2d-new.py")
l2d = importlib.util.module_from_spec(spec); spec.loader.exec_module(l2d)
l2d.log = lambda m, prio=0: print("%s l2d: %s" % (time.strftime("%H:%M:%S", time.gmtime()), m), flush=True)
d = l2d.DhcpRate(l2d.DB())
d.open = lambda: setattr(d, "sock", object())
conf = l2d.DhcpRate.load({"enabled": True, "threshold": 300, "rate": 600})
for _ in range(16):
    d.configure(conf)
    time.sleep(l2d.SYNC)
print("seats=%d verified=%s steps=%d" % (d.seats, d.verified, len(d.steps)))
PY
if [ -z "$had" ]; then sonic-db-cli CONFIG_DB hdel 'DEVICE_METADATA|localhost' synchronous_mode >/dev/null; fi
snap "B after the seating"
