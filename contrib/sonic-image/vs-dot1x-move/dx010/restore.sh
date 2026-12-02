#!/bin/bash
# puts the switch back as before/ recorded it
cd /tmp/dui-dot1x-test
echo "$(date +%s.%N | cut -c 1-14) RESTORE start" >> marks.txt
for p in $(ps -eo pid,args | grep -E "[r]adiusd radius.conf|[t]cpdump -i lo -U -w /tmp/dui-dot1x-test|[w]atch.py Ethernet116|[p]ython3 runner" | grep -v sudo | awk "{print \$1}"); do sudo kill -TERM $p; done
sleep 1
sudo python3 appl3998.py del
sudo bcmcmd "port ce27 lb=none" </dev/null >/dev/null 2>&1
sudo config vlan member del 4093 Ethernet116 && sudo config vlan member add -u 4094 Ethernet116
while read -r key rest; do sudo sonic-db-cli CONFIG_DB hset "$key" port Ethernet116 >/dev/null; done < before/l2mc.txt
sudo sonic-db-cli CONFIG_DB hset "PORT|Ethernet116" learn_mode hardware >/dev/null
sleep 1
sudo sonic-db-cli CONFIG_DB hdel "PORT|Ethernet116" learn_mode >/dev/null
sudo config vlan del 3997 && sudo config vlan del 4093 && sudo config vlan del 4092
sudo sonic-db-cli STATE_DB del "DUI_DOT1X_TABLE|Ethernet116" >/dev/null
echo "$(date +%s.%N | cut -c 1-14) RESTORE done" >> marks.txt
