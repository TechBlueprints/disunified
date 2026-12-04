# The DX010's first boot of `igmp-202511.20261203-0d916cddb` (2026-12-03)

Read-only reductions of that boot; nothing here was captured by writing to the switch.

- `stp-boot-order-20261203.txt`: `contrib/sonic-image/vs-stp-hold/stp-boot-order.py` over the
  switch's `/var/log/swss/sairedis.rec`: where each VLAN sat from its creation on (default,
  holding or its own STP instance), times in the recording's clock (docs/drivers/sonic.md §11.45.5).
- `stp-boot-objects-20261203.json`: `contrib/sonic-image/vs-stp-hold/stp-boot-objects.py
  sairedis.rec journal=<journalctl -o short-precise of the boot> utc_offset=-7` over the same
  recording and the boot's journal: every create, set and remove of a bridge port, VLAN, VLAN member,
  LAG, LAG member, STP instance and STP port, the STP trap's create, each port's host-interface oper
  status, each aggregate's link and each bridge port's mstpd transitions as mstpd logged them, and
  l2d's start and mapping lines; times in seconds after the switch create, ports and aggregates
  relabelled (`p01`..., `lag1`...), no MAC address, host name or other attribute. The switch's clock
  was 10.26 s fast that boot (chrony's correction 3 minutes in); the recording and the journal share
  it, so the times agree with each other, not with a neighbour's log. Read by
  `internal/drivers/sonic/testdata/l2d_gate.py` (§11.46).
