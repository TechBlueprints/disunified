# SONiC 202511 with IGMP snooping and port mirroring: the image build kit

This directory (`contrib/sonic-image/` in the disunified repository) is the
patch series and the scripts that build, check and install the SONiC image
the `sonic` driver's hardware runs. What each patch enables, and when the
image is needed at all, is [`docs/drivers/sonic-running.md`](../../docs/drivers/sonic-running.md)
§3; the record of building and testing it is [`docs/drivers/sonic.md`](../../docs/drivers/sonic.md) §8.

**Licensing.** The patches under `series/` and `series-202611/` modify SONiC, which is licensed
under the Apache License 2.0 (`series/LICENSE`, SONiC's own copy); they are
offered under the same terms. Four of them are upstream pull requests or
commits carried as they are, rebased onto this series' bases (their PR or
commit ids are in the table below); the rest are this project's. The scripts
and the fuzz harness are MIT like the rest of the repository. **The e-mail
addresses in the patch headers are placeholders** (`name@example.net`): this
repository keeps no e-mail addresses in tracked files, so `git am` records
each author by name and the upstream reference in the table is where the
real authorship lives.

Builds community SONiC **202511** with the Micas Networks IGMP/MLD snooping
series (l2mcd daemon, `l2mcorch`/`l2mcmgrd` in swss, `config igmp-snooping` CLI)
for two targets:

- `sonic-vs.img.gz`, the virtual switch, to prove the control path in a guest;
- the Broadcom ONIE images, of which the Celestica DX010 (BCM56960 Tomahawk-1)
  takes **`sonic-broadcom-legacy-th.bin`** (or `sonic-broadcom.bin` with
  `DX010_SAI=xgs`, see below).

The why, the validation plan and the hard unknowns are in
[`docs/drivers/sonic.md`](../../docs/drivers/sonic.md) §8. This directory is the how.

| File | |
|---|---|
| `build.sh` | the unattended build (preflight, prepare, fail-fast packages, vs image, broadcom images, manifest and checksums) |
| `series/` | the patches, one directory per repository, each with a `series` file; `series/BASES` pins the commit each applies to; `series/CONFLICTS.md` is the rebase record |
| `drafts/` | patches written but not yet in a `series` file, so `build.sh` never applies them: `sonic-buildimage/0015` (the DX010's module insert and remove events, `docs/drivers/sonic.md` §11.39), not built; the series has its own 0015, 0016 (2026-11-26) and 0017 (2026-11-27), so it takes the next free number (0018 or later) when it joins |
| `vs-stp-hold/` | (on a VS with the bridge's deb) the VLAN hold of sonic-swss 0006: a Redis MONITOR kept to the VLAN and STP writes, a run-time VLAN, spanning tree off/on/off through the bridge's stored push, a MONITOR from an armed image's first boot, and the parser that reduces them (its README) |
| `vs-stp-test.sh` | (on the VS, after the image's l2mcd is swapped for the one under test) IGMP across a port spanning tree holds: a neighbour namespace without STP with two legs into Ethernet8 and Ethernet12, a host behind Ethernet16, the kernel bridge in user-space STP mode with Ethernet12 blocking; receive, send, leave and STP-off checks (`docs/drivers/sonic.md` §11.43). Without a VS guest, the build host runs the VS image itself: `kvm` in a privileged bookworm slave container with `--network host`, user-mode networking with `restrict=on` and `hostfwd=tcp:127.0.0.1:2222-:22` (a `docker -p` publish of qemu's forward times out at the SSH banner), and a key put in admin's `authorized_keys` over the serial socket. The VS host has no `bridge(8)`, and systemd refuses a fourth swss restart in quick succession |
| `vs-group-walk-test.sh` | (on the VS, disunified-l2d running and the disunified bridge stopped, after the image's l2mcd is swapped for the one under test) a port that is the last member of some groups is blocked by spanning tree, over and over: l2mcd must stay the same process, the port's rows must go and the groups shared with another port must stay (sonic-l2mcd 0020) |
| `dry-run.sh` | (in the Claude desktop app's Terminal panel, run it as `env -u GIT_CONFIG_PARAMETERS ./dry-run.sh`: the panel sets `safe.bareRepository=explicit`, which refuses the script's bare object stores) every check that does not need the build host (the series applies, templates render, YANG parses, rules resolve, CLI compiles); it passed on 2026-11-01 (`dry-run.log`) and again on 2026-11-07 with sonic-buildimage 0013 (the Mac's work clones of sonic-swss and sonic-l2mcd lag the series, so that run fetched those two from upstream; it needs bash 4+, e.g. Homebrew's) |

## Two releases: `RELEASE`

`build.sh` and `dry-run.sh` work on SONiC 202511 unless told otherwise;
`RELEASE=202611` in front of either selects the port to **202611**. Everything
else in this file describes 202511, which stays the release to build until a
202611 image has been confirmed on a switch: images are built and the virtual
switch passed this kit's tests ("202611 on the virtual switch" below), no
switch has booted one.

| | `RELEASE=202511` (default) | `RELEASE=202611` |
|---|---|---|
| patches, bases, rebase record | `series/` | `series-202611/` (same numbers and names, and a sonic-swss 0008 of its own; what is different is in its `CONFLICTS.md`) |
| local branch, first part of the build id | `igmp-202511` | `igmp-202611` |
| the changed containers and the fail-fast stage | Debian bookworm | Debian trixie |
| build trees (`WORK`) | `~/sonic-igmp` | `~/sonic-igmp-202611` |
| SAI for the DX010 (`DX010_SAI=legacy-th` / `xgs`) | 13.2.1.100 / 14.3 | 13.2.1.141 / 16.1 |

```bash
RELEASE=202611 PYTHON=/tmp/v/bin/python ./dry-run.sh
RELEASE=202611 PLATFORMS=vs ./build.sh
```

For 202611 `build.sh` passes `--sysctl net.ipv6.conf.all.disable_ipv6=0` to the build
container through `SONIC_BUILDER_EXTRA_CMDLINE`: a unit test in the release's own
sonic-platform-daemons (`ycabled`, `ipv6_soc`) listens on `[::1]`, which a container on
Docker's default bridge does not have. Set the variable yourself to replace it.

`dry-run.sh` exits 2, not 0, while a repository's directory in the series has no
`series` file: it prints `wait` for each check that needs it, and `build.sh`'s
preflight refuses to start. A repository that needs no patches has a `series` file
holding only a comment.

### 202611 on the virtual switch (2027-01-02)

Image `igmp-202611.20270102-de3173f64`, the whole series; about five hours for all
four images on 16 cores. The results below were the same on the image before it
(`igmp-202611.20261229-5e4a038e9`, without sonic-swss 0008); both are side by side
in `docs/drivers/sonic.md` §11.51.6. `sonic-broadcom-legacy-th.bin` is 1.28 GB
(202511: 1.13 GB); it takes about 2.9 GB of `/host` once installed (2.5 GB) and about as much again
while it installs, for the `.bin` and its unpacked payload.

- Every script here ran with 202511's results: `cli-help-capture.sh` with
  `check-help.py`, `vs-test.sh`, `vs-join-test.sh`, `vs-inject.sh`,
  `vs-stp-test.sh` (stock and LAG), the hold, gate, join, leave and CoPP rigs
  of `vs-stp-hold/`, and `vs-dot1x-move/`.
- Two faults were the driver's and are fixed there: a swss restart that ran
  twice (`docs/drivers/sonic.md` §11.47) and a trap group name the image uses
  itself (§11.42.5). **A switch needs a bridge build with both before it runs
  202611.** The driver's reads and writes against this image, a third fix (a
  breakout of a port that is up, on either release) and the order for a real
  switch are in §11.51.
- The upgrade, the rollback and the dead-man running out were rehearsed with
  `sonic-upgrade.sh` and `post-upgrade-check.sh`: `config_db.json` came through
  byte for byte, and `db_migrator` changed the running database only
  (`VERSIONS`, `DEVICE_METADATA synchronous_mode` where it was absent, rows for
  the new features). What is changed under 202611 is not in 202511's
  configuration after a rollback.
- Not shown by a virtual switch: the SAI and its counters (202611 starts syncd
  with `-G` on Broadcom), the platform modules and fan control, ACLs,
  snooping, mirroring and CoPP in the chip, and the real boot's timing.

The rigs assume some things that a VS does not have by itself: `vs-test.sh`
wants the L2 preset (`sonic-cfggen -H -k Seastone-DX010 --preset l2 -p`), not the
routed factory default; run `vs-hosts.sh down` before `vs-stp-test.sh`, whose
`setup-lag` also wants Ethernet20-32 out of the preset's Vlan1000; and where
the bridge has run, `config vlan member del` and a port channel's members are
refused until its `L2MC_STATIC_*` rows for those ports are removed (and a
member's MTU must be the port channel's).

## The series in one table

| Repo | Patch | What |
|---|---|---|
| sonic-buildimage | 0001 | sonic-net/sonic-buildimage#24327: docker-l2mcd, rules, service, CoPP trap group for IGMP/MLD, YANG |
| | 0002 | the daemon submodule pointed at `jasper-hou-micas/sonic-l2mcd-micas@651a13b` (the PR's URL does not exist and it adds no gitlink); two rule fixes |
| | 0003 | drops the PR's unrelated changes (gNMI write access, gNMI templates and YANG, a default `eth0 admin up`) |
| | 0004 | Seastone `sai.profile`: `SAI_STATS_ST_CAPABILITY_SUPPORTED=0`, `SAI_STATS_EXT_SWITCH_SUPPORTED=0` (202511 orchagent's telemetry query crashes the Tomahawk-1 SAI otherwise) |
| | 0005 | DX010 on the legacy-TH SAI 13.2.1.100, like the Arista 7060CX; legacy-TH BDE modules in the ONIE image |
| | 0006 | CoPP for snooping: IGMP only, no MLD, 128/160 pps, queue 1 |
| | 0007 | sonic-net/sonic-buildimage#27355 (open, unchanged): the Celestica `sonic_platform` wheels shipped to pmon again (202511 dropped them: no fans/PSUs/temps on a DX010, #27291) |
| | 0008 | swss-common, sonic-mgmt-common, sonic-gnmi and sonic-mgmt-framework build against libyang-dev 3 (as master and 202605); with libyang-dev 1 and 3 one package, the old rules let a compile meet the wrong one |
| | 0009 | the libyang3-dev-done gate retired: nothing installs libyang-dev 1 any more (master: #27629) |
| | 0010 | the two snooping YANG models without imports of sonic-vlan/port/portchannel (they changed the generic config updater's behaviour and broke 7 sonic-utilities tests) |
| | 0011 | sonic-net/sonic-buildimage#26983 (open, unchanged): `dx010_cpld` `setreg_store` one byte short; kernel 6.12's FORTIFY_SOURCE traps it at the watchdog disarm, so a 202511 DX010 never finishes booting |
| | 0012 | Seastone `fancontrol-F2B`: the fan floor PWM 89 -> 51 (35 % -> 20 %) and the ramp starting at an intake of 35 C instead of 26; measured on a DX010 (ASIC ~56 C in a 23-25 C room, fans OK; 15 % rejected). The direction file is what the boot script copies over `fancontrol`, so it is the only file that persists a floor |
| | 0013 | Seastone `sensors.conf`: the SO-DIMM's JC-42.4 thermal sensor (`jc42-i2c-1-18`) given limits of 85/95 C (JEDEC's normal and extended DRAM range). Its registers come up at 0 C, and sensord logged its normal ~35 C as an ALARM once a minute, ~1,400 syslog lines a day; the registers take the write, and `sensors -s` at pmon start applies it |
| | 0014 | the legacy-TH module package ships and loads `linux-bcm-genl`, which it already builds: the legacy-TH SAI sets a port's sFlow rate through its `/proc/bcm/genl/psample/rate`, so without it every sFlow session fails in the SAI (`cannot open knet link sample proc`). The classic-XGS half of sonic-net/sonic-buildimage#26360 (which did the sdklt `linux_bcmgenl`); loaded after `linux-knet-cb`, before syncd makes its netifs. The DX010's unknown-unicast storm detection reads those samples (disunified `docs/drivers/sonic.md` §11.24) |
| | 0015 | Seastone: the two lm75b at 0x48 (front-panel sensor 1 on bus 5, rear-panel sensor 1 on bus 14) get their own high limits. `sensors.conf` had two `lm75b-i2c-*-48` entries, both matched both sensors, and libsensors applied the first one's 50 C to both, so the thermal policy went to full fan speed once rear-panel sensor 1 passed 50 C instead of 70. A chip name cannot name the bus (the `bus` statement goes by adapter name, shared with another bus), so `sensors.conf` keeps one entry without a limit and `platform-modules-dx010.init` writes both limits by bus. It touches the platform package's `debian/` init file, which make does not track (as 0014). Measured by hand on a DX010 2026-11-26 (`docs/drivers/sonic.md` §11.15); the init script's run at boot not yet exercised |
| | 0016 | Seastone: Celestica's fancontrol (`services/fancontrol/fancontrol`, which the DX010's package copies over pmon's `/usr/sbin/fancontrol`) follows the highest of several sensors per PWM. `FCTEMPS`, `MINTEMP`, `MAXTEMP` and `THYST` may each be a `+`-joined list, one entry per sensor; each cycle every sensor's duty is computed as for a lone sensor and the highest is written. An unreadable or non-numeric sensor ends it with the fans at full (a non-numeric reading used to count as 0 C), every listed file is checked at start, a malformed list refuses the file. One sensor per PWM behaves as before (identical PWMs on four tables' sweeps, bash 3.2 and 5.2.15). `MULTISENSOR=1` marks it for the driver, whose Quiet table on a DX010 then names all five board sensors, each at full speed at its own high limit (disunified `docs/drivers/sonic.md` §11.15). Installed by hand on a DX010 2026-11-26 and run in pmon: the five-sensor table written, one sensor other than the chip one shown driving the fans; not yet in a built image |
| | 0017 | Seastone: the same fancontrol takes a sensor whose reading can go stale. A per-sensor `MAXAGE` (a `+`-joined list as `THYST`'s, 0 for a board sensor) gives a file of two lines, the reading's time then the reading; while it is missing, not a reading above 0 or older than `MAXAGE` seconds either way, that sensor asks for full speed, and the table applies again at its next fresh reading. Its file need not exist at start. The time comes first, so a fancontrol without 0017 reads millions of degrees and runs full. Tables without the line behave as before (identical PWMs on 0016's sweeps). `SENSORAGE=1` marks it for the driver, whose Quiet table on a DX010 then names the switch chip's own monitors too, copied from orchagent's ASIC sensors poller by the driver's helper (disunified `docs/drivers/sonic.md` §11.15). Run against fake files with the script's own functions; not yet in pmon or a built image |
| sonic-swss | 0001 | sonic-net/sonic-swss#3950: `l2mcorch`, `l2mcmgrd` (includes the upstream fix of the reviewed `memcpy` bug) |
| | 0002 | port mirroring recorded as supported when the SAI answers no to `SAI_PORT_ATTR_INGRESS/EGRESS_MIRROR_SESSION`: the legacy-TH SAI says no and binds anyway (disunified `docs/drivers/sonic.md` §11.9-11.10) |
| | 0003 | orchagent's outer `SRC_MAC`/`DST_MAC` matches (`<mac>` or `<mac>/<mask>`) and a built-in `L2` table type (PORT/LAG; `SRC_MAC`, `DST_MAC`, `ETHER_TYPE`, `OUTER_VLAN_ID`), with `AclOrchTest.L2Acl_Mac_Matches`: a reduced port of sonic-net/sonic-swss#2554 (open since 2022) for UniFi's switch MAC ACL rules (disunified `docs/drivers/sonic.md` §11.7.8). The package build does not run the mock tests; run them in the slave container |
| | 0004 | `l2mcorch`'s count of a port's L2MC group members kept to the SAI members on its bridge port (a port that was a group member and a multicast router port at once kept a count with no member left after its link dropped), and a port's members dropped with its VLAN membership and before its bridge port changes: `removeBridgePort` refused on that count after setting the bridge port admin down, and the next VLAN added reused it, so a native-VLAN move left the port learning nothing until a swss restart (disunified `docs/drivers/sonic.md` §8.15). `L2mcOrchTest`'s four cases fail without it; with it the whole mock suite (607 tests) passes in the slave container |
| | 0005 | a LAG's L2MC group members taken out of the chip before its members change (added, status, removed) and made again after: the legacy-TH SAI fixes a LAG member's egress ports to the members distributing when it is made, and refuses its removal ITEM_NOT_FOUND once another has started distributing; `RemoveL2mcEntry` removes the members before the entry, so a refused one no longer leaves a record of an entry the chip has lost (on the DX010 the uplink's seven reserved groups, out of the chip until a reboot, and 159 `rv:-7` lines; disunified `docs/drivers/sonic.md` §8.16). `L2mcOrchTest`'s three new cases fail without it; with it the whole mock suite (610 tests) passes in the slave container |
| | 0006 | a VLAN held until an external spanning tree maps it: while CONFIG_DB `STP_EXTERNAL\|GLOBAL` `hold` = `enabled`, StpOrch makes an STP instance with no STP port at its start (published as STATE_DB `STP_TABLE\|GLOBAL` `hold_instance`), `PortsOrch::addVlan` puts each new VLAN in it before it can have a member, a VLAN whose mapping goes returns to it, and the row's removal releases every held VLAN to the default instance first; without the row nothing changes. The mock tests `StpHoldTest`. A breakout asks about the row (no YANG model): the driver takes it out for the breakout (disunified `docs/drivers/sonic.md` §11.45) |
| | 0007 | StpOrch reads the default STP instance on its own when the SAI refuses it together with the maximum (the VS does; without it no VLAN ever leaves its own instance there, and 0006's release cannot be shown). The mock test `StpHoldTest.DefaultInstanceReadAlone` |
| | 0008 (202611 only) | the bridge port StpOrch made for a port in no VLAN is removed, with the port's last STP port and at the removal of the port or the LAG: a state that arrived after the port's last VLAN left one that nothing removed, orchagent refused the port's removal for good and `config interface breakout` gave up after 60 s (disunified `docs/drivers/sonic.md` §11.51.3). The mock tests `StpOrchBridgePortTest`. In the image since 2027-01-02 |
| sonic-sairedis | 0001 | syncd polls a port that cannot read one counter of its start-up batch with the counters it can read: the batch's set is the first port's (the legacy-TH SAI answers no stats capability query) and is read per port in one call (no bulk stats), so a cage split before swss starts had lanes with no counters at all, the 25G lanes lacking `SAI_PORT_STAT_IF_IN_FEC_SYMBOL_ERRORS` (disunified `docs/drivers/sonic.md` §11.41). Compiled in the slave container; its unit test (`FlexCounter.bulkAddPortLackingOneCounterOfItsBatch`) not yet run. Not yet in an image |
| sonic-swss-common | 0001 | the `schema.h` table names from sonic-net/sonic-swss-common#1093 |
| | 0002 | upstream `1431c3d`: DefaultValueProvider on libyang 3 (libyang 1 fallback kept) |
| sonic-mgmt-common | 0001 | upstream `cdb612e` (#157): CVL on libyang 3, CI hunk on 202511's bookworm paths |
| sonic-utilities | 0001 | sonic-net/sonic-utilities#4100: `config igmp-snooping …`, `show igmp-snooping …`, MLD equivalents |
| sonic-l2mcd | 0001 | bounds the same `memcpy`-from-`c_str()` bug in the daemon's `l2mcd_sync.cpp`, which upstream did not fix |
| | 0002 | a malformed IGMP/MLD packet is dropped, counted and logged at most once per family every 10 s |
| | 0003 | the IGMPv3 report and query parsers held to the message length (record walk, aux words, record types, query sources, zero checksum) |
| | 0004 | the IPv4 lengths checked against the bytes received (else `tot_len` bytes are forwarded to router ports); the tagged-MLD buffer offset |
| | 0005 | the MLD receive path and MLDv2 parsers held to the bytes received |
| | 0006 | the group state machine read one source past every record's list |
| | 0007 | one IGMP receive socket per port: every port-list resend or link change opened another, each parsing and forwarding every packet |
| | 0008 | an older-version querier is elected against and its port learned as a router port (a v3 VLAN dropped every IGMPv2 query); queries leave from the VLAN interface's address, which SONiC keeps under the VLAN id, not from 0.0.0.0 (found live on the DX010 2026-11-05, `docs/drivers/sonic.md` §8.14) |
| | 0009 | the VLAN's address found whatever `ve_ifindex` holds: on the DX010 it is the bare VLAN id, which 0008's fallback missed (group-specific queries still from 0.0.0.0); also the MLD query source, static reports to router ports and the querier's own address |
| | 0010 | the per-VLAN debug lines that `-n 1` routes to syslog go at INFO, not NOTICE (l2mcmgrd sets l2mcd to its swss level, NOTICE, at start, so ~75 lines/s reached the remote log host); the per-frame IPv6 ERRs of a VLAN without MLD snooping are counted (`mld-off`, `non-mld` in `l2mcd_ctl -c 10`) |
| | 0011 | a port a breakout deletes and creates again keeps its own index (4096 + N for EthernetN) instead of 4096 + its kernel ifindex, which was another port's: Ethernet0's for a lane reported before its netdev, Ethernet<ifindex>'s otherwise; that port lost its sockets, its tree and its group memberships (found on the DX010 2026-11-15, `docs/drivers/sonic.md` §11.25.3) |
| | 0012 | a closed port socket's libevent event is freed, not only deleted (128 bytes per socket) |
| | 0013 | `mcgrp_stop_phy_port()` no longer reads and clears the membership `mcgrp_destroy_mbrshp_entry()` has just freed: every group member's link-down, a port leaving its VLAN, snooping turned off on a VLAN and a version change reached the freed memory (IGMP and MLD; flagged in the Micas PR's review on 2026-02-20, never fixed; harmless with glibc's allocator, `docs/drivers/sonic.md` §8.13) |
| | 0014 | a report, leave or MLD done from a port the port db holds no name for is dropped and counted (`rx_bad_if`): the IGMP report and leave paths and the three MLD handlers passed the NULL name to `l2mcd_is_peerlink()`, whose `std::string` threw `std::logic_error` and aborted the daemon (the DX010, 2026-11-15: an IGMPv3 report on the index a breakout had left nameless, from l2mcd's core; `docs/drivers/sonic.md` §8.13) |
| | 0015 | a static group's refresh timer keeps running when one of its ports stops: `mcgrp_stop_phy_port()` deleted it for the whole group, so every other static member of the group lapsed 260 s after its last renewal until a static port came up again (the DX010's uplink, 2026-11-15, each time a looped test cage lost link); the refresh now renews only a port that is up, and the link-up replay no longer leaks a port-tree node (`docs/drivers/sonic.md` §8.17) |
| | 0016 | the port db holds a name and its index once each way: `portdb_add_ifname()` refuses a second name at a named index and a name at a second index (the name already at its own index is no change), and `l2mcd_port_list_update()` stops on a refused add. Before, the first name stayed a key of the index, and its delete freed the second name's string while that was still a key (the freed "Ethernet115" key at index 4096 in the core behind 0014); a VLAN snooped for IPv4 and IPv6 lost a string. `docs/drivers/sonic.md` §8.13 |
| | 0017 | a VLAN numbered 2048 or higher is not taken for a GRE tunnel port when one of its ports stops: `mcgrp_stop_phy_port()` tested the VLAN id with `is_ip_tnnl_port()` (2048..10240) and set the port's entry to index 16384, left in the VLAN's port list; each link-up made a second entry (without the tagged flag), and every forwarded query logged `Interface not found for phy_port:16384` once per dead entry (the DX010 in Vlan4094, 2026-11-16: 44 entries, about 7,000 lines a day; `docs/drivers/sonic.md` §8.18) |
| | 0018 | `l2mcd_ctl`'s dumps hold a line to their 4000-byte buffer: `j += snprintf(pbuf + j, 4000 - j, ...)` took `j` past the end on a long line and the next size negative, a write past the buffer (a VLAN's port list from about 333 entries, a port's VLANs from about 800); every append now goes through `pbuf_append()` (`docs/drivers/sonic.md` §8.18) |
| | 0019 | l2mcd takes no part in snooping on a port that is not forwarding: it reads each port's kernel bridge port state (AF_BRIDGE `RTM_NEWLINK` on its netlink socket, an AF_BRIDGE dump at start and on `ENOBUFS`; `NLA_F_NESTED` masked in `l2mcd_parseRtattr()`), drops IGMP/MLD from such a port before parsing it (`not-fwd`), sends nothing out of one (`tx-not-fwd`), takes a port that stops forwarding out of its groups and router-port entries as at a link-down, and keeps a static group or router port configured there unmade until it forwards. A LAG member follows its LAG; a port with no known state does not forward; a bridge without STP forwards on every port with link (the DX010, 2026-11-25: a port l2d held blocking became a router port and a group member; `docs/drivers/sonic.md` §11.43) |
| | 0020 | a walk over an AVL tree finds its place again by the items' keys: `trav_refresh()` compared the items themselves, without the key's offset the other tree functions add, and ran off the tree (`Assertion 'i != NULL' failed`) when `mcgrp_stop_phy_port()` deleted a group above one that stayed (the DX010, 2027-01-01: 36 aborts in a night, each as spanning tree blocked a LAG; `docs/drivers/sonic.md` §8.19). 0021 in `series-202611` |

## `l2mcd-fuzz/`: the daemon's packet parsers under ASan, UBSan and libFuzzer

`harness.c` drives l2mcd's own `receive_igmp_packet()` / `receive_mld_packet()`
after configuring it through its own IPC handler, one heap buffer per packet of
exactly the received size; `stubs.c` replaces the APPL_DB sync layer. Run on the
build host (the bookworm slave image, no network, dummy links; nothing is sent):

```bash
cd l2mcd-fuzz
./run.sh build src-fixed                 # a copy of the daemon's tree, series applied
./run.sh regress src-fixed               # one named case per finding; all must say clean
HARNESS_LOGARGS=/dev/null ./run.sh regress src-fixed    # with the per-VLAN debug log's arguments evaluated
./run.sh fuzz src-fixed igmp 14400 4     # seconds, workers; crashes land in out/<tree>/crash-igmp
```

`run.sh regress` writes each case's packet to `corpus/`, the fuzzers' seeds.
The three `query-src-*` cases (0009) are not packet cases: each sends Vlan100's
address before or after the snooping enable, or forces `ve_ifindex` to the bare
VLAN id the DX010 runs with, and checks the source of the group queries and of a
general query; each must be run by name (`run.sh regress` does).

`member-link-down`, `mld-member-link-down` and `member-vlan-leave` (0013) are not
packet cases: Ethernet4 and Ethernet8 join 239.1.2.3 (ff3e::1 for MLD), then
Ethernet8's link goes down, or it leaves Vlan100, through l2mcd's own link-event
function or IPC handler. Each checks that the group keeps Ethernet4 alone and that
one member deletion went to APPL_DB, under Ethernet8; each must be run by name.
The APPL_DB stub counts a deletion where l2mcd sends it, `l2mcsync_add_l2mc_entry()`
with `op_code` 0 (before 2026-11-15 it counted only `l2mcsync_del_l2mc_entry()`,
which no C file calls, so no case could see a deletion).

`static-member-link-down`, `mld-static-member-link-down`, `static-member-reported` and
`mld-static-member-reported` (0015) are not packet cases either: Ethernet4 and Ethernet8 are
made static members of 239.1.2.3 (ff3e::1) through l2mcd's own IPC handler, then Ethernet8
loses link (or, in the `-reported` controls, Ethernet4 also reports the group), then 600 s
pass on l2mcd's own clock (`l3_ref_time`) and its one-second wheel timer. Ethernet4 must stay
a static member with no deletion sent, Ethernet8 must stay out while it has no link and be a
static member again at its link-up; each must be run by name.

The six `port-no-name-*` cases (0014: `port-no-name-v2-report`, `-v3-report`, `-v2-leave`, `mld-port-no-name-v1-report`, `-v2-report`, `-done`) take Ethernet8's name out of the port db with l2mcd's own `portdb_delete_ifname()`, its tree and sockets kept, as a breakout left Ethernet0's on the DX010, and send one message of that type on it. Each checks that it is dropped and counted in `rx_bad_if`, not forwarded, and makes no membership; each must be run by name. The stub of `l2mcd_is_peerlink()` aborts on a NULL name, with the caller's stack, as the real one does (its `std::string` throws `std::logic_error`, which nothing catches); before 2026-11-15 it accepted NULL, so no case could see the abort.

The three `portdb-name-*` cases (0016: `portdb-name-overwrite`, `-moved`, `-twice`) call l2mcd's own `portdb_add_ifname()` and `portdb_delete_ifname()` on free indexes 4000 and 4001: a second name at a named index, the name at a second index, the name twice at its own index, then a delete of the first name. Each checks that every name and index agrees both ways after each step and that the deletes leave nothing allocated (ASan's allocated-bytes count; LeakSanitizer cannot see the lost string, because the hash leaves a deleted key's pointer in its slot). Before 0016 the first is a heap-use-after-free in `string_key_compare()`; each must be run by name.

`port-flap-vlan4094` and `port-flap-vlan100` (0017) run the whole setup in that VLAN (the harness's VLAN id is a variable for them; `run.sh` adds a `Vlan4094` link) with Ethernet8 a tagged member, take Ethernet8's link down and up three times through `l2mcd_portstate_update()`, then feed an IGMP and an MLD general query on Ethernet4. Each class's port list must hold one entry per port and none at `PORT_INDEX_INVALID`, Ethernet8's still tagged, and l2mcd must log no `Interface not found for phy_port` line (the log wrapper counts it). Vlan100 is the control: it passes without 0017.

`cli-long-port-list` and `cli-long-vlan-bitmap` (0018) make one dump line longer than `l2mcd_cli.c`'s buffer (400 more entries in the VLAN's IGMP port list; Ethernet8 marked a member of 4094 VLANs), run the dump into a temporary file and check that no line reaches 4000 characters. Each must be run by name.

The `stp-*` cases (0019: `stp-rx`, `stp-tx`, `stp-leave`, `stp-static`, their `mld-` twins, `stp-unknown`, and the controls `stp-off` and `mld-stp-off`) run l2mcd's own netlink socket (`l2mcd_nl_init()`, the bridge port dump) and its handler (`l2mcd_nl_msg()`) against a kernel bridge: `run.sh` makes Ethernet4 and Ethernet8 ports of a bridge `Bridge` without STP, and a case sets Ethernet8's state with `bridge link set ... state`, the AF_BRIDGE call mstpd makes. The state that does not forward is `disabled`: on a bridge without STP the kernel makes every other state forwarding again at once, and a bridge outside the initial network namespace cannot be in user-space STP mode (blocking itself is tested on the VS, `vs-stp-test.sh`). Each checks what crosses Ethernet8 (receive: no router port, no member, nothing forwarded; send: no query, report or l2mcd's own general query out of it, no static router port made), that a member and router port that stops forwarding is deleted in APPL_DB, that a static group waits for forwarding, and that a port taken out of the bridge does not forward. Written against what l2mcd does, so the tree before 0019 runs them and fails each; each must be run by name.

The `groups-*` cases (0020: `groups-link-down`, `mld-groups-link-down`, `groups-vlan-leave`, and the control `groups-link-down-all`) make Ethernet8 a member of 24 groups and Ethernet4 of the lowest 3 of them, then take Ethernet8's link down or take it out of the VLAN. The 3 must keep Ethernet4 alone and the others must go. Before 0020 the walk over the groups aborts after its first deletion; the control, where Ethernet4 joins nothing and every group goes, passes without it. Each must be run by name.

`port-list-breakout` (0011, 0012) is not a packet case either: it drives the port-list messages and link events of a breakout through l2mcd's own handlers, with dummy links it adds and deletes in the container (one created as ifindex 40), and checks that a port outside the split keeps its index, tree, sockets and group membership.

## The build host

Planned for: Debian 12 x86_64, 16 cores, 64 GB, 400 GB disk, Docker. As a
Proxmox guest: CPU type **host** (the vs image is installed by running KVM inside
the build, so the guest needs nested virtualisation and `/dev/kvm`), virtio
SCSI on SSD with discard, one disk of 400 GB.

One-time setup, as a normal user with sudo:

```bash
sudo apt-get update
sudo apt-get install -y git make python3 pipx curl ca-certificates docker.io tmux
sudo usermod -aG docker "$USER"          # then log out and in again
pipx install jinjanator && pipx ensurepath
echo overlay | sudo tee /etc/modules-load.d/overlay.conf && sudo modprobe overlay
```

Debian 12's `docker.io` is 20.10.24, above the 20.10.10 the bookworm/trixie
build slaves need; Docker's own `docker-ce` works too. `j2` must be on `PATH`
(`apt install j2cli` is the alternative to jinjanator). The build refuses to run
as root.

Copy the kit over (this directory, without any `src/` work clones) and check
the host:

```bash
tar -czf sonic-igmp-kit.tgz --exclude=src --exclude=dryrun --exclude=inspect -C contrib sonic-image
scp sonic-igmp-kit.tgz buildhost:
ssh buildhost 'tar -xzf sonic-igmp-kit.tgz && mv sonic-image sonic-igmp-kit'
ssh buildhost 'cd sonic-igmp-kit && ./build.sh preflight'
```

## Running it

```bash
tmux new -s sonic
cd ~/sonic-igmp-kit && ./build.sh 2>&1 | tee ~/sonic-igmp-build.out
```

Stages, each logged to `$WORK/logs/<stage>.log` with its duration in
`$WORK/logs/durations` (`WORK` defaults to `~/sonic-igmp`):

1. **preflight**: OS, not root, Docker version and group, `j2`, overlay,
   `/dev/kvm`, cores, memory, free disk, GitHub reachable.
2. **prepare**: clone sonic-buildimage 202511, check out the base in
   `series/BASES` on a local branch `igmp-202511`, `git am` its series,
   `make init` (all submodules, about 6-10 GB), verify that swss,
   swss-common, utilities and l2mcd are at their series' bases, `git am` theirs,
   write `MANIFEST`. Any patch that does not apply stops the build here.
3. per platform (`vs`, then `broadcom`), in its own copy of the prepared tree
   (`tree-vs`, `tree-broadcom`; the trees are relocatable after `make init`):
   `make configure PLATFORM=…`; on the first platform the **fail-fast** stage
   builds `libswsscommon`, `l2mcd`, `swss` and `docker-l2mcd` in the bookworm
   slave, so a compile error in the series shows within about an hour; then the
   image.
4. **collect**: images to `$OUT/<build id>/` (`OUT` defaults to `$WORK/out`) with `SHA256SUMS`, `MANIFEST`
   (every commit and the series' sha256s) and `BUILD_ID`.

The build id is `igmp-202511.<BUILD_NUMBER>-<short sha of the prepared
buildimage branch>` (SONiC's own `sonic_get_version`); `show version` on the
switch prints it. Record it with the image, as `docs/drivers/sonic.md` §1 asks
for the stock builds (and `docs/drivers/sonic-running.md` §3.3 for the ids the DX010 has run).

Settings (environment variables; all in the header of `build.sh`):
`WORK`, `OUT`, `JOBS` (`SONIC_BUILD_JOBS`, default 4), `DX010_SAI` (`legacy-th` or
`xgs`), `BUILD_NUMBER` (default the UTC date), `FOLLOW_HEAD=1` (build on the
current 202511 tips with `git am -3` instead of the pinned bases),
`FAILFAST`, `PLATFORMS`, `VS_DOCKER=1` (also `docker-sonic-vs.gz`), `RESUME=1`
(re-run one platform without re-copying its tree, so make continues where it
stopped).

After a failure: read the stage log and the package log `build.sh` points at,
fix, then `RESUME=1 ./build.sh vs` (or `broadcom`). A patch that stops applying
under `FOLLOW_HEAD=1` is the moment to rebase the series (the work clones are
under `src/` on the Mac, branch `igmp-202511`).

**A new patch on an already-built tree needs more than `RESUME=1`** (2026-11-15,
0014). make does not track a package's `debian/` files, so after the patch is
applied the old `.deb` counts as up to date. The top Makefile does the same for an
existing `target/sonic-*.bin`. Move aside the changed package's `.deb` under
`target/debs/<dist>/` and the platform's `.bin`s, then run `RESUME=1`. Don't
use a package's clean target: it walks the bookworm phase again and rebuilt
unrelated packages (libswsscommon) for an hour before it was stopped.

Even so, a broadcom resume after `configure` rebuilds most of the image, the
kernel and GRUB included: 2-2.5 h on a 16-core build VM (2026-11-16 and 2026-12-02). GRUB's
build runs its own test suite. Its `grub_cmd_sleep` test times a sleep, and it
failed the 2026-12-02 image stage after 95 min while other test runs had the VM
at load 16. The same `RESUME=1` on an idle VM passed. Run nothing else heavy on
the build VM during an image stage (it failed again on 2026-12-03 beside a swss
mock-test build). A tree built from the same prepared tree has the same GRUB
packages: copying another tree's `target/debs/trixie/grub*.deb` in before make
reaches them skips the test.

**A changed package on a built tree, without `configure`** (2026-12-03, swss
0006/0007): move aside the package's `.deb` and the platform's `.bin`s, apply
the patch in `src/`, and run `BUILD_NUMBER=<n> make SONIC_BUILD_JOBS=8
target/sonic-broadcom.bin` in the tree. That rebuilt only swss, the dockers
that install it and the three images: 70 minutes, against 2-2.5 h for
`RESUME=1 ./build.sh broadcom`, whose `configure` step brings the kernel and
GRUB back in. `build.sh`'s collect does not run: copy the `.bin` to `$OUT`
with its checksum and a MANIFEST line yourself.

To check what went into an image, unpack the `.bin`. It is a shell header, then a
tar after the `exit_marker` line (`sed -e '1,/^exit_marker$/d'`), holding
`installer/fs.zip`. That zip holds `fs.squashfs` (the host's files, with
`usr/share/sonic/device/<platform>/`), `dockerfs.tar.gz` (the containers' layers,
under `overlay2/*/diff/`) and `platform.tar.gz` (the platform `.deb`s, installed
at first boot). The bookworm slave has `unsquashfs` and `dpkg-deb`.

## How long

Estimated before the first build; each run writes its own `durations` file:

| Stage | 16 cores, 64 GB, SSD, `JOBS=4` |
|---|---|
| prepare (clone, `make init`) | 15-30 min |
| build slaves, bookworm and trixie (first time only, shared by both trees) | 40-70 min |
| fail-fast packages | 45-90 min |
| vs image (rest of it) | 2.5-4 h |
| broadcom images (own tree, everything rebuilt including the kernel; three ONIE images: broadcom, broadcom-dnx, broadcom-legacy-th) | 3-4.5 h |
| **total, unattended** | **about 7-10 h** |

Disk: about 120 GB per platform tree after its build plus about 15 GB of slave
images; both trees fit in 400 GB with room for one rebuild. Network: several GB
of Debian, PyPI, GitHub and Broadcom SAI downloads per tree.

## `DX010_SAI`: which Broadcom SAI the DX010 gets

202511 moved the Broadcom XGS SAI to 14.3 and split Tomahawk-1 off to a
"legacy-TH" SAI pinned at 13.2.1.100, moving only the Arista 7060CX-32S to it.
A DX010 on stock 202505 runs 13.2.1.36. Default `legacy-th` keeps it on the
13.2.1 family (patch 0005) and its image is `sonic-broadcom-legacy-th.bin`;
`xgs` leaves 0005 out and the DX010 installs `sonic-broadcom.bin` with SAI 14.3,
which nobody upstream has reported running on a Tomahawk-1. Both SAIs carry the
L2MC entry and group API and default their internal L2MC feature flag to on
(`docs/drivers/sonic.md` §8.8 has the inspection).

## What not to do with the result

Nothing here touches a switch. Installing on the DX010 follows the validation
plan in `docs/drivers/sonic.md` §8 and its rules for live work (§11.3):
`sonic-installer install` adds an image beside the running one, the factory and
202505 images stay, and `sonic-installer cleanup` is never run.

## Installing and testing the result

- **`sonic-upgrade.sh`** (run on the switch as admin): `arm <image.bin> <sha256>
  [minutes]` installs the image beside the running one, keeps the running image as
  the GRUB default, boots the new one once, and puts a dead-man in its overlay that
  reboots back unless `confirm` runs first. It carries the SSH host keys, admin's
  authorized_keys and password, and -- when the bridge built them there -- the
  static `mstpd`/`mstpctl`, so spanning tree needs no rebuild (docker, DNS,
  internet) in the window, and since 2026-12-03 the disunified driver's own
  files (disunified-l2d with its unit, hook and `/etc/sonic/disunified`, the
  802.1X hostapd, the fan die helper), so the first boot runs spanning tree
  from systemd as an ordinary reboot does; it prints what it carried
  (disunified `docs/drivers/sonic.md` §11.45). `confirm` leaves them. `/home/admin` does not come
  along, so `arm` leaves the script in `/host`: on the new image run
  `bash /host/sonic-upgrade.sh confirm` (or `rollback`, `status`). To arm an image that an
  earlier arm installed, `sonic-installer remove -y <image>` first (arm refuses and
  says so): re-arming it in place would boot the config it migrated then. The
  202511 vs image takes 6.8 GB installed plus the installer while it installs (`/tmp`
  is the running image's overlay on `/host`, not memory): delete the installer once
  it is installed, before the reboot. Don't pipe `confirm`/`rollback` into `head`
  (now harmless: SIGPIPE is ignored and sonic-installer logs to
  `/host/sonic-upgrade.log`).
  **The install needs memory the size of the installer.** The installer unpacks its
  whole payload into a tmpfs (1.2 GB for the 202611 image), and `sonic-installer`
  adds its own 1 GiB swap file only when available memory is under 1200 MiB and
  `/host` has 4 GiB free. A 4 GB switch with 1238 MiB available got none, ran out
  of memory two minutes into the install and panicked (`vm.panic_on_oom=2`): it
  rebooted into the running image with the old second image already deleted and
  the new one half written (2027-01-02). So `arm` sets up its own 2 GiB swap file
  (`/host/sonic-upgrade.swap`) before it installs, checks that it is on, passes
  `--skip-setup-swap`, and removes it when the install ends or stops; it refuses,
  before anything is deleted, when `/host` has less than 4 GiB free or memory
  with the swap would not hold the installer and 1 GiB beside it. With it the
  same install ran in 2.5 minutes with at least 500 MiB available throughout and
  at most 437 MiB in swap. An arm after a cut-off install needs nothing by hand:
  the image's `install.sh` clears the half-written directory.
  **Installing deletes every other image.** The image's own `install.sh`, run from
  a running SONiC (as `sonic-installer install` runs it), removes every
  `/host/image-*` except the running image and the new one -- on the DX010 the
  factory 20181130.77 image went that way. `arm` names what it will delete before
  installing; keep a copy of anything that matters (and the ONIE path) first.
- **`arm ... trace`** (the DX010's second trial, 2026-11-02): places in the new
  image's overlay, removed again by `confirm`: a boot trace every 2 s
  (`/host/sonic-upgrade-trace.log`, synced, so a hard reset cannot lose it); a
  feeder that arms the DX010 CPLD watchdog for 120 s once `dx010_cpld` is up and
  feeds it every 20 s, so a kernel hang resets the box into GRUB's default
  (`/host/sonic-upgrade-wdpet.log`; stopping it leaves 300 s, which the next boot
  turns off); `watchdog-control`'s `watchdogutil disarm` run with its output,
  exit code and time in `/host/sonic-upgrade-wdu.log`; and a sysctl file that
  panics on a soft or hard lockup or an oops and reboots 20 s later
  (`hardlockup_panic=1` beside SONiC's own `softlockup_panic=1`,
  `panic_on_oops=1`). Each trace line carries whether `dx010_cpld`'s `setreg` and
  `getreg` exist and are writable and the CPLD's 0x141 as read then. `confirm`
  first turns the CPLD watchdog off and reads 0x141 back (0x0 three tries, then
  `watchdogutil disarm`); if it does not read 0 it stops with exit 4 and leaves
  the dead-man and GRUB's default alone. Then it removes every trial piece and
  restores the sysctls, so the image is a plain install. Background: 202505's `reboot` arms
  the CPLD watchdog for 180 s, and only the next boot's `watchdogutil disarm`
  (the platform `Watchdog()` constructor) turns it off.
- **`post-upgrade-check.sh`** (run on the switch as admin): is the switch on the new
  image the switch it was? `before` on the old image, right before `arm`, records the
  state in `/host/post-upgrade-check/before.json` and leaves the script in `/host`;
  `bash /host/post-upgrade-check.sh after [seconds]` on the new image,
  inside the dead-man's minutes and before `confirm`, reads it again and compares:
  containers, orchagent and syncd (and whether syncd runs with `-G`), link, speed,
  MTU and FEC of every port, port channels and their members, VLAN members, ACL
  tables and rules, the mirror session, addresses and the default route, the snooping
  tables, what the chip does with each protocol's CPU trap, the split lanes' counters, and this boot's syslog (failed FDB and ACL
  creates, ACL match fields orchagent left out, the kinds of error line the old image
  did not log). CONFIG_DB differences are named by row and field, never with a value.
  Exit status 1 with a `FAIL` line: do not confirm. It writes nothing but that
  directory (root's, 0700: the record holds a copy of CONFIG_DB).
- **`vs-test.sh`**: §8.9 V1-V3, V6, V7 on a VS. `RELEASE=202611` for an
  image of that series (the default is 202511). **`vs-hosts.sh up`** gives a VS
  with one NIC two test hosts (veth pairs `eth3`/`eth4` = Ethernet8/Ethernet12,
  far ends in namespaces h1/h2, nothing leaves the VM; restarts swss), and
  **`vs-join-test.sh`** runs V4 (IGMPv3 and IGMPv2 joins and leaves from the hosts'
  own kernels) and V5 (querier). Snooping at the CLI's default IGMP version 2
  ignores v3 reports: the test sets 3.
- **`vs-inject.sh`**: the l2mcd parser fixes end to end on a VS: h1 sends each of
  `l2mcd-fuzz`'s regression packets (copied to `/tmp/corpus`) as a tagged frame
  into a snooping VLAN; l2mcd's `malformed-igmp` count and pid after each. Inside
  the VM only -- never onto a LAN or at a switch in service.
- The earlier 0009 (in `../igmp-build-retired/`) left gNMI and the management
  framework out; an image built with it needs, after an upgrade from 202505, `config
  feature state gnmi disabled`, the same for `mgmt-framework`, and `config save -y`
  (202505's config enables both; featured and monit report the missing units).
