#!/usr/bin/env bash
# stp-push.sh enabled|disabled (on the VS): the bridge's stored push with
# switch.stp.status set, then the bridge restarted: it applies the push
# without a controller, as after any restart. Waits for its reconcile.
set -eu
want=$1
f=/host/disunified/state/vs/device.json
sudo systemctl stop disunified
sudo python3 - "$f" "$want" <<'PY'
import json, sys, re
p, want = sys.argv[1], sys.argv[2]
d = json.load(open(p))
d["system_cfg"] = re.sub(r"(?m)^switch\.stp\.status=.*$", "switch.stp.status=" + want, d["system_cfg"])
json.dump(d, open(p, "w"), indent=1)
PY
since=$(date '+%Y-%m-%d %H:%M:%S')
sudo systemctl start disunified
for i in $(seq 90); do
  sudo journalctl -u disunified --since "$since" --no-pager | grep -q "reconciled system_cfg" && break
  sleep 2
done
sudo journalctl -u disunified --since "$since" --no-pager | grep -E "apply l2|VLAN hold|reconciled" | cut -c1-240
