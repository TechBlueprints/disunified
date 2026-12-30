# The kit's 202611 VS image `igmp-202611.20261229-5e4a038e9` (the lab VS, 2026-12-29)

Beside `sonic-vs-igmp-202511.20261203-0d916cddb/`, the same captures of the release before;
`docs/drivers/sonic.md` §11.51 compares the two.

- `collect-leave.txt`: `collect.py` with the leave hooks installed by the bridge (the l2d
  section's `leave`); `config-help.txt`: this image's `config ... --help` texts, for the
  contract tests that start the driver on every capture.
- `leave-before.txt`, `leave-after.txt`: `contrib/sonic-image/vs-stp-hold/leave-capture.py` before a
  leave and right after one (`internal/drivers/sonic/testdata/l2d_leave.py`).

Scrubbed with `scripts/sanitize-sonic.py`.
