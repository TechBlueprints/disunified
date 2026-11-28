# IGMP across a blocking port: the virtual switch and the harness (2026-11-26)

`docs/drivers/sonic.md` §11.43. Captured on the kit's 202511 virtual switch
(`SONiC.igmp-202511.20261101-de9675d44`, under KVM in a container on the
build VM, user-mode network, nothing on a LAN) with
`contrib/sonic-image/vs-stp-test.sh`, and by the l2mcd fuzz harness's
`stp-*` cases. The only MACs are lab ones, replaced: the neighbour's bridge
`02:00:00:00:00:01`, the host h3 `02:00:00:00:00:13`, the switch
`02:00:00:00:00:fe`; libevent pointers are `0xPTR`.

| Directory | What |
|---|---|
| `stp-0018/` | the run with the DX010's l2mcd 0001-0018 (`l2mcd.sha256`, byte-identical to the switch's): every STP check fails, every control passes |
| `stp-0019/` | the same run with 0001-0019: all pass; `l2mcd-ctl-after.txt` is `l2mcd_ctl -c 10`'s counters and `-c 2`'s port lines afterwards |
| `stp-0018-loop/` | the first 0018 run, with the neighbour's own IGMP snooping on: its bridge sent the host's report to the leg into Ethernet12, and 0018 looped it (`T-nbrb.txt`: 23,913 IGMP frames out of blocking Ethernet12 in 14 s, the first 20 kept). Its controls are not meaningful (the script's capture of h3 had a bug that run) |
| `lag-0018/`, `lag-0019/` | `vs-stp-test.sh run-lag`: PortChannel1 (Ethernet20 + 24) forwarding, PortChannel2 (Ethernet28 + 32) blocking, each with LACP to a bond of the neighbour's (bond1 `02:00:00:00:00:21`). Phases L1-L5 (the script's header); `*-ctl2.txt` are `l2mcd_ctl -c 2` port dumps, `L5-dump-line.txt` l2mcd's start-up dump line after the feature was turned off and on (empty for 0018, which logs none; the file first held the 0019 run's line, which the grep had taken from the host's log, corrected 2026-11-26). 0019: 27 of 27; 0018 fails every check on the blocking LAG |
| `harness/` | `run.sh regress` on the trees without and with 0019 (`regress-*.txt`), and each `stp-*` case's checks (`stp-cases-*.txt`) |

Per run: `<phase>-<leg>.txt` is one line per IGMP frame that arrived on that
leg (source MAC, IGMP type, source IP, `OWN` when the source is the
neighbour's own bridge MAC); `<phase>-mrouter.txt` and `-member.txt` are the
APPL_DB `L2MC_MROUTER_TABLE` / `L2MC_MEMBER_TABLE` keys of Vlan100 after the
phase; `RT-nbr0-own-address.txt` is the neighbour kernel's "own address"
lines while Ethernet12 blocked, `nbr0-own-address.txt` those of the whole run
(L and O forward on purpose); `bridge-port-state.txt` the kernel states at
the start (3 forwarding, 4 blocking). Phases: R receive (the neighbour's
query and report on blocking Ethernet12), T send (its query on Ethernet8,
h3's join), L leave (Ethernet12 forwarding, heard, blocking again), O STP
off.
