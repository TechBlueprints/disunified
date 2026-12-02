#!/bin/bash
# ctl.sh start|startdie <n>|stop|kill: the candidate runner, by the pid of the python process itself
cd /tmp/dui-dot1x-test
case $1 in
start) sudo setsid sh -c "echo \$\$ > /tmp/dui-dot1x-test/runner.pid; exec python3 runner.py >> runner.txt 2>&1 < /dev/null" > /dev/null 2>&1 < /dev/null & sleep 1; echo "$(date +%s.%N | cut -c 1-14) RUNNER start $(cat runner.pid)" >> marks.txt ;;
startdie) sudo setsid sh -c "echo \$\$ > /tmp/dui-dot1x-test/runner.pid; DUI_DIE_AT_STEP=$2 exec python3 runner.py >> runner.txt 2>&1 < /dev/null" > /dev/null 2>&1 < /dev/null & sleep 1; echo "$(date +%s.%N | cut -c 1-14) RUNNER start $(cat runner.pid) to die at step $2" >> marks.txt ;;
stop) sudo kill -TERM $(cat runner.pid); echo "$(date +%s.%N | cut -c 1-14) RUNNER stop" >> marks.txt ;;
kill) sudo kill -9 $(cat runner.pid); echo "$(date +%s.%N | cut -c 1-14) RUNNER kill -9" >> marks.txt ;;
esac
n=$(ps -eo args | grep -c "[p]ython3 runne"); echo "runners: $n"
