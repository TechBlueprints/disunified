#!/usr/bin/env bash
# bootmon.sh <label> (on the VS, as admin, after sonic-upgrade.sh arm): puts a
# Redis MONITOR into the armed image's overlay that starts with its first boot,
# as soon as the database container answers, and keeps parse_hold.py's lines in
# /host/hold-boot-<label>.monitor. A test piece only: remove it after the boot
# (sudo systemctl disable --now hold-bootmon; it is not sonic-upgrade.sh's).
set -eu
label=$1
. <(sudo cat /host/sonic-upgrade.state)
rw=/host/image-${new#SONiC-OS-}/rw
sudo mkdir -p "$rw/etc/systemd/system/multi-user.target.wants" "$rw/usr/local/sbin"
sudo tee "$rw/usr/local/sbin/hold-bootmon.sh" > /dev/null <<EOT
#!/bin/sh
until docker exec database redis-cli ping 2>/dev/null | grep -q PONG; do sleep 0.2; done
echo "\$(date +%s.%N) bootmon: database answers" > /host/hold-boot-$label.monitor
docker exec database redis-cli monitor | grep -a --line-buffered -E 'VLAN|STP|COLDVIDS' >> /host/hold-boot-$label.monitor
EOT
sudo chmod 755 "$rw/usr/local/sbin/hold-bootmon.sh"
sudo tee "$rw/etc/systemd/system/hold-bootmon.service" > /dev/null <<'EOT'
[Unit]
Description=test: Redis MONITOR from the first boot (vs-stp-hold)
After=docker.service

[Service]
ExecStart=/usr/local/sbin/hold-bootmon.sh

[Install]
WantedBy=multi-user.target
EOT
sudo ln -sf /etc/systemd/system/hold-bootmon.service "$rw/etc/systemd/system/multi-user.target.wants/hold-bootmon.service"
echo "boot monitor placed in $rw for $new"
