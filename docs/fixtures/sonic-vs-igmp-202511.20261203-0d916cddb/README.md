# The kit's VS image `igmp-202511.20261203-0d916cddb` (the lab VS, 2026-12-03)

- `stp-hold-firstboot-20261203.txt`: first boots of this image and the one before, reduced by
  `contrib/sonic-image/vs-stp-hold/parse_hold.py` (docs/drivers/sonic.md §11.45.4).
- `gate-<run>-20261203.txt`: `contrib/sonic-image/vs-stp-hold/gate-report.py` over a
  `gate-rig.sh` run's `sairedis.rec`, journal (`--utc`), `watch.log` and the neighbour's pcaps:
  `before-3`/`before-4` with main's l2d, `after-2`/`after-3`/`after-4` with the release gate,
  orchagent held 20 s or 35 s at boot (§11.46.3). Times are seconds after the switch create; the
  VS's names only.
- `leave-runs-20261203.txt`: the leave's lab runs (docs/drivers/sonic.md §11.47.3) with
  `contrib/sonic-image/vs-stp-hold/leave-rig.sh`: the switch's log lines, the far ends' carrier and
  ASIC_DB's port admin states for `sudo reboot`, `systemctl reboot`, a swss restart, `config
  reload`, an aborted reboot and the fast-reboot argument.
- `leave-before.txt`, `leave-after.txt`: `contrib/sonic-image/vs-stp-hold/leave-capture.py` before a
  leave and right after one (`internal/drivers/sonic/testdata/l2d_leave.py`).
- `collect-leave.txt`: `collect.py` with the leave hooks installed by the bridge (the l2d
  section's `leave`); `config-help.txt`: this image's `config ... --help` texts, for the
  contract tests that start the driver on every capture.
- `join-runs-20261204.txt`: the join's lab runs (docs/drivers/sonic.md §11.48.3) with
  `contrib/sonic-image/vs-stp-hold/join-rig.sh`, reduced by `join-report.py`: per run, l2d's gate,
  join and mstpd lines, the far ends' carrier, the APPL_DB admin states of the rig's ports, and the
  first BPDU from the switch after each plain far end's link-up; seconds after the gate's start.
