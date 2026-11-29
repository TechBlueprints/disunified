# The VLAN / STP-instance order on a lab VS (docs/drivers/sonic.md §11.44)

Run on the kit's VS (see the build-VM recipe in `contrib/sonic-image/README.md`), as admin, with
disunified-l2d installed by hand as the driver installs it: `disunified-l2d.service` in
`/etc/systemd/system`, `l2d.py` as `/usr/local/sbin/disunified-l2d`, a static mstpd and mstpctl in
`/usr/local/sbin` (the DX010's own build works), `/etc/sonic/disunified/l2.json` with
`{"stp":{"enabled":true,"version":"rstp","priority":32768}}`, and a VLAN with members (the VS's
default config routes every port: `config interface ip remove` first). Nothing here is saved.

- `vs-run.sh <label> old|new <vid> [port]`: makes the VLAN and adds the port in the old order
  (`config vlan add`, then the member) or the new one (the port batch's two wait lines first:
  `new-order-3003.batch` in `$HOME`, the output of `sonic.STPMapWaitLines(3003)` plus the member add),
  under a Redis `MONITOR`, then removes both.
- `vs-swss.sh <label>`: one `systemctl restart swss` under the same `MONITOR`. systemd refuses a
  third swss restart within a few minutes (`start-limit-hit`); `systemctl reset-failed swss` then.
- `parse_mon.py <monitor> <vid>` and `parse_restart.py <monitor> <vid>` (on the Mac) reduce a
  `MONITOR` to the VLAN's order: `docs/fixtures/sonic-vs-igmp-202511.20261101-de9675d44/vlan-stp-order-20261126.txt`.
