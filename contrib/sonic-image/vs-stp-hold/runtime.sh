#!/usr/bin/env bash
# runtime.sh <label> [vid] [port] (on the VS): a VLAN made and given a member at
# once, as the driver's batches did before 11.44 (the worst order), then the
# member and the VLAN removed; under mon.sh's MONITOR.
set -u
label=$1 vid=${2:-3002} port=${3:-Ethernet8}
cd "$(dirname "$0")"
./mon.sh start "$label"
sudo config vlan add "$vid"
sleep 0.25
sudo config vlan member add "$vid" "$port"
sleep 6
sudo config vlan member del "$vid" "$port"
sudo config vlan del "$vid"
sleep 3
./mon.sh stop
