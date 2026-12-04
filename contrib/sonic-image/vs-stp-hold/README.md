# The VLAN hold on a lab VS (docs/drivers/sonic.md §11.45)

Run on the kit's VS under KVM on the build host (the recipe is `vs-stp-test.sh`'s row in
`contrib/sonic-image/README.md`; give the guest's overlay a larger virtual size and grow
partition 3 and its file system with `growpart` and `resize2fs` over `qemu-nbd` first: an
image install needs about 9 GB free on `/host`). The VS has no internet (`restrict=on`), so
mstpd and mstpctl are copied in as the static binaries a switch built (the driver's
`build-mstpd.sh`). Nothing here leaves the VM.

- `setup.sh [addr]` (on the VS): every port an untagged member of Vlan4094, the in-band
  address there, saved -- the DX010's L2, so an image install migrates it.
- The bridge on the VS: the `.deb` (`scripts/build-deb.sh`, packed on the build host) with
  `options.transport: local` and `options.probe: 127.0.0.1:22`, and a `device.json` whose
  stored push is a captured DX010 push (`docs/fixtures/controller-10.6.109/system_cfg-dx010-portfeat-0-baseline.txt`)
  and whose controller (`127.0.0.1:8080`) never answers: it runs on its stored push alone, as
  an on-switch bridge does before its first inform. `/host/disunified` belongs to admin.
- `mon.sh start <label>` / `mon.sh stop`: a Redis `MONITOR` of the database container kept to
  the VLAN and STP writes, in `~/hold-test/<label>.monitor`.
- `runtime.sh <label> [vid] [port]`: a VLAN made and given a member at once (the worst
  order), then both removed, under the MONITOR. Stop the bridge first (`sudo systemctl stop
  disunified`): it deletes a VLAN no push names.
- `bootmon.sh <label>` (after `sonic-upgrade.sh arm`): a MONITOR that starts with the armed
  image's first boot, in `/host/hold-boot-<label>.monitor`. A test piece, not the upgrade's.
- `stp-boot-order.py <sairedis.rec[.gz]>... [hold=<oid>]` (on the Mac, on a copy of a switch's
  `/var/log/swss/sairedis.rec`): the same question from orchagent's SAI recording, for the last
  boot in it -- each VLAN's instance history with times, the first link and the first forwarding
  STP port, and whether a VLAN with a member was ever in the default instance. No MONITOR needed,
  so it reads a boot after the fact (the DX010's, §11.45.5).
- `parse_hold.py <monitor> [label]` (on the Mac): each VLAN's instance over the capture --
  default, held or own -- and how long it had a member in the default instance.

The reduced timelines are `docs/fixtures/sonic-vs-igmp-202511.20261203-0d916cddb/stp-hold-*.txt`.

The release gate (docs/drivers/sonic.md §11.46):

- `gate-rig.sh setup | arm <label> [stop_secs] [nochip] | collect <label> | teardown` (on the VS):
  a neighbour bridge with a single leg (Ethernet8) and an LACP leg (PortChannel1 = Ethernet20 +
  Ethernet24 against a bond) to the switch, both run by one mstpd; at each armed boot orchagent is
  stopped once the LAG members are in ASIC_DB and continued `stop_secs` later, and BPDUs are dropped
  at the member links' ingress while ASIC_DB has a member disabled (a model of the chip, see the
  script's header). `setup` stops the bridge for the runs (it would undo the PortChannel and reinstall
  its own l2d); put the l2d under test at `/usr/local/sbin/disunified-l2d` before `arm`.
- `gate-report.py <run dir>` (on the Mac): the chip's completion, mstpd's start, the first BPDU on
  each leg, each port's opening in the kernel and the chip, and any instant with all four ports
  forwarding. Outputs: `docs/fixtures/sonic-vs-igmp-202511.20261203-0d916cddb/gate-*.txt`.
- `stp-boot-objects.py <sairedis.rec[.gz]> journal=<journal> utc_offset=<h>` (on the Mac): a boot
  reduced to the chip's spanning-tree objects in order, ports relabelled, for
  `internal/drivers/sonic/testdata/l2d_gate.py`.

The leave (docs/drivers/sonic.md §11.47):

- `leave-rig.sh setup | boot | farend | asic | bpdu <nbr> [count] | teardown` (on the VS): three far
  ends on veth pairs made before syncd starts (Ethernet0, Ethernet8, Ethernet20 get link), a logger
  of their carrier and one of ASIC_DB's port admin states every 0.2 s, both stopped after swss and
  syncd in a shutdown, and a persistent journal; `bpdu nbr3` trips BPDU guard on Ethernet8. Install
  the bridge's deb first: it installs the leave unit and the platform's reboot pre-check itself.
- `leave-capture.py` (on the VS, `python3 - < leave-capture.py`): what the leave reads, for the
  scrubber and `internal/drivers/sonic/testdata/l2d_leave.py`.

The join (docs/drivers/sonic.md §11.48):

- `join-rig.sh setup | arm <label> [hold=<s>] [noagg] [kill=<s>] [nocarrier] | collect <label> |
  teardown` (on the VS): a host on Ethernet0, a neighbour with a plain leg (Ethernet8) and an LACP
  aggregate (PortChannel1 = Ethernet20 + Ethernet24), both run by the switch's mstpd; a watcher
  logging the far ends' carrier and the ports' APPL_DB admin states every 20 ms, holding orchagent
  back (`hold`), killing l2d in the gate (`kill`), and mirroring each far end's carrier onto the
  switch's netdev as hardware has it (off with `nocarrier`); tcpdump of BPDUs on the far ends from
  the boot. A swss restart: `arm <label>`, `sudo systemctl restart rig-join-watch`, start the
  tcpdumps by hand, restart swss. `setup` stops the bridge; put the l2d under test at
  `/usr/local/sbin/disunified-l2d` first, and back the bridge's own one up to put it back.
- `join-report.py <run dir>` (on the Mac): the timeline from the rig's start, any plain far end
  linked between the gate's start and mstpd's, and the first switch BPDU after each link-up.
  Output: `docs/fixtures/sonic-vs-igmp-202511.20261203-0d916cddb/join-runs-20261204.txt`.
