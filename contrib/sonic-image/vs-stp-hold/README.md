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
