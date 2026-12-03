# The kit's VS image `igmp-202511.20261203-0d916cddb` (the lab VS, 2026-12-03)

- `stp-hold-firstboot-20261203.txt`: first boots of this image and the one before, reduced by
  `contrib/sonic-image/vs-stp-hold/parse_hold.py` (docs/drivers/sonic.md §11.45.4).
- `gate-<run>-20261203.txt`: `contrib/sonic-image/vs-stp-hold/gate-report.py` over a
  `gate-rig.sh` run's `sairedis.rec`, journal (`--utc`), `watch.log` and the neighbour's pcaps:
  `before-3`/`before-4` with main's l2d, `after-2`/`after-3`/`after-4` with the release gate,
  orchagent held 20 s or 35 s at boot (§11.46.3). Times are seconds after the switch create; the
  VS's names only.
