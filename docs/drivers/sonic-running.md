# Running a SONiC switch under disunified: the two deployments and the image

The `sonic` driver bridges a community SONiC switch into the UniFi Network
controller. There are two places the bridge can run, and two kinds of image
the switch can run. This page is the map of those four combinations: what
each gives you in UniFi, what it costs, and where the detail is. It is
written from the Celestica Seastone DX010 (Broadcom BCM56960 Tomahawk-1,
32x QSFP28), the one unit the driver has run on, as of 2026-11-02.

| | Stock community image | The patched 202511 image (§3) |
|---|---|---|
| **Bridge over SSH** from a container or host (§1) | the general case: any SONiC switch, ports/VLANs/LAG/STP/ACLs; no IGMP snooping, no port mirroring on a 202511 Broadcom image | everything the driver does, plus the image's own features, from a bridge behind the switch |
| **Bridge on the switch** as a systemd service (§2) | the same features with no dependency on anything the switch carries | the DX010 as a UniFi-managed core switch: what runs on Clint's unit today |

The driver itself is the same binary and the same code path in all four;
the deployment changes one option (`options.transport`), the image changes
what SONiC can do when asked.

## 1. Deployment A: the bridge over SSH

The original shape. (Proxmox and the Arista can run on their device too.) The bridge
runs in the release container (or as a binary on any host), logs into the
switch as its login user over SSH with a key, reads the Redis databases in
one `exec` per poll and writes the controller's config through SONiC's
`config` CLI and `sonic-db-cli`. [`docs/install.md`](../install.md) §1-6 is
the procedure; the device entry is the one in
[`deploy/config.example.yaml`](../../deploy/config.example.yaml):

```yaml
  - name: sw1
    driver: sonic
    ssh: admin@192.0.2.10            # the login user (passwordless sudo) and the switch's in-band address
    model: USWF07D
    options:
      ssh_key: /etc/disunified/ssh/id_ed25519
      known_hosts: /etc/disunified/ssh/known_hosts
      # native_vlan: "4094"          # the VLAN that stands in for UniFi's VLAN 1 (SONiC cannot create VLAN 1)
      # l2d: "off"                   # no RSTP / loop protection through disunified-l2d (on by default)
      # igmp: "on"                   # IGMP snooping through l2mcd (the series' image only; off until §8.9 H4)
```

What is specific to this shape:

- **Reachability is proven by dialling.** An address move from the
  controller's IP Settings is confirmed by opening a fresh SSH connection to
  the new address before the old one is removed; if it does not answer the
  move is undone. The first spanning-tree enable is confirmed the same way
  (a fresh connection cancels l2d's dead-man timer).
- **The bridge is behind the switch.** If the switch is the core of the
  LAN, the bridge's own path to it and to the controller runs through the
  links it configures. A bad push, a reboot of the bridge's host, or a boot
  order that brings the host up before the switch shows the switch as
  offline in UniFi and leaves nothing to push to it.
- **One SSH login per cycle** (about every 70 s), as the login user. The
  controller's pushed SSH keys land in that user's `authorized_keys` in a
  marked block, beside the bridge's own key.
- Image upgrades on the switch do not touch the bridge; l2d and mstpd are
  re-installed by the driver when it finds them missing.

Verified live in this shape: the SONiC virtual switch on 202505 (every
control feature, [`sonic.md`](sonic.md) §6.6), the DX010 on 202505 (read
side, locate, forced speed, breakout, restart, RSTP; §10-11.6) and the DX010
on the patched 202511 image (the full retest, §11.8). The replay tests in
`internal/informloop/replay_sonic_*_test.go` run every recorded push through
this transport.

## 2. Deployment B: the bridge on the switch

Since 2026-11-02 the bridge can run **on** the SONiC switch, as a host-level
systemd service installed from a `.deb`, executing the driver's commands
locally as the login user. The design and what ran live are in
[`sonic-on-switch.md`](sonic-on-switch.md); the procedure is
[`docs/install.md`](../install.md) §7. The config differs in one option:

```yaml
  - name: sw1
    driver: sonic
    ssh: admin@192.0.2.10            # the user the service runs as, and the switch's in-band address
    model: USWF07D
    options:
      transport: local               # exec on this switch; ssh_key / known_hosts are ignored
      # probe: 192.0.2.1:8080        # host:port the switch must keep reaching (default: the controller's inform address)
```

What is specific to this shape:

- **No dependency on anything the switch carries.** The bridge reboots with
  the switch and resumes from its saved state in `/host/disunified`, as a
  real UniFi switch's agent does. A UniFi Restart is `sudo reboot` on the
  box the bridge runs on; the controller shows it offline for the two
  minutes the DX010 takes to boot and then connected again.
- **Reachability is proven by a TCP probe, not a dial.** There is nothing
  to dial from the switch itself, so an address move is confirmed by a TCP
  connection to `options.probe` (the controller's inform host and port by
  default) bound to the new address as its source; if it fails the move is
  undone the same way. The first STP enable is confirmed by the same probe,
  unbound. The driver stays UniFi-free: `main` fills the probe from the
  inform URL.
- **Everything persistent lives in `/host/disunified`** (the switch's one
  directory that survives an image install): `config.yaml`, `env` (the
  controller API key, mode 0600), `state/`, the reply log, and the
  installed `.deb` itself. The binary and the unit are in the image's
  overlay and vanish with an image install; SONiC's own first-boot
  mechanism puts them back (below).
- **Image upgrades carry the bridge.** On its first boot a new SONiC image
  installs every `.deb` found in its `platform/<platform>/` directory
  (`/etc/rc.local`). The upgrade script copies the installed deb from
  `/host/disunified` there before the reboot, so the bridge comes back with
  its config and state. Updating the bridge is `dpkg -i` of a new deb and
  replacing that one file; no image rebuild, no reboot.
- **The switch's own TCP stack is now in the path.** This is the one thing
  the SSH shape never exercised: the inform is a 60 KB POST sent *from* the
  switch, and SONiC's VLAN netdevs default to MTU 9100 while the ports may
  run 1500. The driver now keeps every managed VLAN's netdev MTU equal to
  the ports' (in CONFIG_DB and in the kernel) and the loop reconciles every
  cycle whether or not the controller answered, so a swss restart that
  recreates the netdevs at 9100 is repaired on the next cycle
  ([`sonic.md`](sonic.md) §12).
- The bridge's secrets sit on the switch. The login user already has
  passwordless root, so the switch holds nothing it could not already reach.
- The journal is the log: `sudo journalctl -u disunified -t disunified`.

**Moving a switch between the two shapes** needs no re-adoption: the
adopted key is `state/<name>/device.json`. Stop the old bridge (remove the
device's entry from the container's config and restart it, or stop the
service), copy that file to the new place, start the new bridge. One running
bridge per adopted key. The DX010 was moved from the container to the switch
on 2026-11-02 this way ([`sonic-on-switch.md`](sonic-on-switch.md) §10a);
the reverse is the same steps backwards.

**Which to choose.** Over SSH for a switch at the edge, for several switches
from one bridge, and for a first try (`-collect-once` from anywhere). On the switch for a core switch, or wherever the bridge
must not depend on the links it manages. The driver's features are the same
in both.

## 3. The image: stock, or patched

The driver targets community SONiC as published: the Azure build pipeline's
latest `202505` (or `202411`, `master`) image for the switch's platform
([`sonic.md`](sonic.md) §1). Everything in §1 and §2 above works on a stock
image. Two things do not, and one platform needs help:

| Capability in UniFi | Stock 202505 | Stock 202511 | Patched 202511 (this repo's image) |
|---|---|---|---|
| Ports, names, speed, FEC, VLANs, LAG, jumbo, storm control, NTP, syslog, SNMP, time zone, hostname, SSH keys, Restart, locate, breakout, static IP | yes | yes | yes |
| RSTP, BPDU guard, edge ports, loop protection | yes, through **disunified-l2d** (mstpd built on the switch by the driver; no patch, §4) | yes, the same | yes, the same |
| Rogue DHCP Server Detection, switch IP ACL rules | yes, the driver's own ACL tables (no patch, §4) | yes | yes |
| **Port mirroring** | yes: 202505's orchagent binds without asking (verified on the VS; expected on the DX010, not run there) | **no on Broadcom SAIs that answer the capability query wrongly** (the DX010's legacy-TH SAI, Tomahawk-5 per upstream #28139): the CLI refuses, orchagent creates the session unbound; the driver refuses with a note | **yes, verified live on the DX010 2026-11-02**: `sonic-swss 0002` takes the gate out and the chip binds both directions (`sonic.md` §11.10) |
| **IGMP snooping** | no: community SONiC has no snooping daemon; the driver logs the keys | no | the Micas l2mcd series built in and verified on the virtual switch; on the DX010 the chip takes snooping and group entries and refuses optimised flood (§8.14); the driver writes the keys behind `options.igmp` (§3.3) |
| **The DX010 itself on 202511** | n/a | **does not run**: orchagent's telemetry query crashes the Tomahawk-1 SAI, the CPLD driver panics kernel 6.12 on its first write, pmon has no platform (no fans, PSUs, temperatures) | runs: the four platform patches (§3.1) |
| **Switch MAC ACL rules** | no: no L2 table type or outer-MAC match in orchagent; refused with a log | no | **yes, written and `Active` in the chip on the DX010 2026-11-06**, the entry matching exactly the blocked MAC's frames (a dropped switched frame not yet seen: one linked port): `sonic-swss 0003` (`sonic.md` §11.7.8) |
| Unknown-unicast storm detection (anomaly 4) | not on the DX010's legacy-TH SAI (no sampling without `linux-bcm-genl`); untried on other SAIs | the same | **yes, verified by hand on the DX010 2026-11-15**: sonic-buildimage 0014 loads the module the SAI samples through, l2d counts the flooded unicast in the samples ([`sonic.md`](sonic.md) §11.24) |
| Port isolation, 802.1X, LLDP-MED off | yes, by the driver itself (`sonic.md` §11.12, §11.26) | yes | yes |

The patched image is **not** required for the driver. It is required for
IGMP snooping anywhere, for port mirroring on a 202511 Broadcom image whose
SAI lies about it, for switch MAC ACL rules, and for a Tomahawk-1 on 202511 at all.

### 3.1 The patch series, by what it enables

The series is the build kit in [`contrib/sonic-image/`](../../contrib/sonic-image/)
(`series/`, one directory per SONiC repository with a `series` file,
`BASES` pinning the commit each applies to, `CONFLICTS.md` the rebase
record, `build.sh` the unattended build, `dry-run.sh` the checks that need
no build host, `sonic-upgrade.sh` the install script, `l2mcd-fuzz/` the
harness the daemon's parsers were fuzzed with). Every patch applies with
`git am` to the pinned `202511` base of its repository; the kit's README is
the build procedure, [`sonic.md`](sonic.md) §8.6 the record of preparing
it. The patches are Apache-2.0 like SONiC (`series/LICENSE`); the e-mail
addresses in their headers are placeholders, by this repository's rule.

**Running a Tomahawk-1 (the DX010) on 202511 at all** -- platform patches,
two of them upstream's own fixes carried unchanged:

| Patch | What | Why it is needed | Upstream |
|---|---|---|---|
| sonic-buildimage 0004 | Seastone `sai.profile`: `SAI_STATS_ST_CAPABILITY_SUPPORTED=0`, `SAI_STATS_EXT_SWITCH_SUPPORTED=0` | 202511's orchagent asks the SAI for streaming-telemetry capability at start; the Broadcom SAI null-dereferences on a Tomahawk-1 (syncd SIGSEGV, swss crash-loop) | sonic-sairedis #1788 (the crash), #1795 (the opt-out); the DX010 part of sonic-buildimage #28160 |
| sonic-buildimage 0005 | the DX010 on the **legacy-TH SAI** 13.2.1.100 (`platform_asic broadcom-legacy-th`) and the legacy-TH BDE modules in the ONIE image; the switch then takes `sonic-broadcom-legacy-th.bin` | 202511 moved the XGS SAI to 14.3 and split Tomahawk-1 off to a separate train, but only the Arista 7060CX-32S was moved; the DX010 (the same chip) would get 14.3, which nobody reports running on a TH1 | sonic-buildimage #25878, #26136 (the split), #28125 (the BDE modules) |
| sonic-buildimage 0007 | the Celestica `sonic_platform` wheels installed into the device directory again | 202511's trixie rework of the Celestica packaging dropped them; pmon then has no platform API, so `show platform fan/psustatus/temperature/syseeprom` report nothing and the hardware tables in UniFi are empty | **sonic-buildimage #27355** ("Restore Celestica platform API wheels", open; fixes #27291), cherry-picked unchanged |
| sonic-buildimage 0011 | `dx010_cpld.c` `setreg_store`: `char clone[count + 1]` | `strcpy` into `char clone[count]` is one byte short; kernel 6.12's FORTIFY_SOURCE traps it (`kernel BUG at lib/string_helpers.c:1040`) on the first CPLD register write, which is the platform watchdog's disarm at boot: the switch never finishes booting 202511 | **sonic-buildimage #26983** ("Fix VLA size in setreg_store for DX010", open; issue #26885), cherry-picked unchanged |
| sonic-buildimage 0012 | Seastone `fancontrol-F2B`: MINPWM/MINSTOP 89 -> 51 (20 %), MINTEMP 26 -> 35 on all ten fans | not needed to run: the stock table keeps the fans at 35 % or more in any room, loud for a home rack. The boot script copies the direction file over `fancontrol` at every boot and pmon copies that in, so only this file persists a floor; before this patch the floor lived in the running image's overlay and every image install reset it. Measured on the DX010: fans OK at 3,900-4,300 rpm, ASIC ~56 C at a 23-25 C intake (52 at 25 %, 45 at 35 %); 15 % tried and rejected, the ASIC passed 62 C still rising. Carrying the LAN the same 20 % read 68 C (2026-11-24), so the bridge's Quiet is 25 % since 2026-11-25, on a ramp that follows the switch chip, and replaces an image's table on its first cycle (`sonic.md` §11.15) | -- (ours, 2026-11-03) |
| sonic-buildimage 0013 | Seastone `sensors.conf`: `chip "jc42-*"` with `set temp1_max 85`, `set temp1_crit 95` (and a label) | not needed to run: the SO-DIMM's JC-42.4 thermal sensor comes up with its limit registers at 0 C, so pmon's sensord logged its normal ~35 C as `Sensor alarm: Chip jc42-i2c-1-18 ... [ALARM]` once a minute, ~1,400 syslog lines a day, stock and on every image. The registers take the write; `lm-sensors.sh` runs `sensors -s` from the platform's file at every pmon start. 85/95 C is JEDEC's normal and extended DRAM range | -- (ours, 2026-11-07; nothing upstream handles a jc42 on any platform) |
| sonic-buildimage 0014 | the legacy-TH module package installs `linux-bcm-genl.ko` (the SDK already builds it) and loads it after `linux-knet-cb`, unloads it before `psample` | the legacy-TH SAI sets a port's sFlow rate through `/proc/bcm/genl/psample/rate`, which only that module makes; without it every sFlow session fails in the SAI (`cannot open knet link sample proc`). The DX010's unknown-unicast storm detection (anomaly 4, [`sonic.md`](sonic.md) §11.24) reads those samples; without 0014 bit 4 is not reported and the driver says so once. Loaded after syncd it knows no netif, so it belongs in the module init | the classic-XGS half of sonic-net/sonic-buildimage#26360 (merged for the sdklt `linux_bcmgenl` only; master's legacy-TH package still omits it) |
| sonic-sairedis 0001 | syncd's start-up batch: a port that fails the read of the batch's counter set is probed on its own and polled with what it reads (`addObjectWithOwnCounters`) | not needed to run. The legacy-TH SAI answers no stats capability query, so the batch's set is its first port's (a 100G port), and has no bulk stats, so each port is read once with all of it. A cage split before swss starts then has lanes without a single counter: the 25G lanes lack `SAI_PORT_STAT_IF_IN_FEC_SYMBOL_ERRORS`. The lane switch reports nothing, and orchagent warns about each lane's PFC counters every 5 min. Until an image has it, the driver re-sends such a port's flex counter entry ([`sonic.md`](sonic.md) §11.41). In the images since 2026-12-02 | sonic-net/sonic-sairedis#1774 does it with a rework, off by default since #2000; not on 202511 |

**IGMP snooping** -- the Micas Networks series (unmerged upstream drafts,
2025-26) plus what building and testing it needed:

| Patch | What | Upstream |
|---|---|---|
| sonic-buildimage 0001 | `docker-l2mcd`, build rules, service, the CoPP trap group for IGMP/MLD, YANG models | sonic-buildimage #24327 (draft), squashed |
| sonic-buildimage 0002 | the daemon submodule pointed at `jasper-hou-micas/sonic-l2mcd-micas@651a13b` (the PR names a repository that does not exist and adds no gitlink); two rule fixes | -- |
| sonic-buildimage 0003 | the PR's unrelated changes removed (gNMI write access, gNMI/x509 YANG, a default `eth0 admin up`) | -- |
| sonic-buildimage 0006 | CoPP as UniFi's own SONiC switches do it: IGMP only, no MLD, 128/160 pps, queue 1 | the ECS's own `copp_cfg`, described in [`sonic.md`](sonic.md) §8.11 |
| sonic-buildimage 0010 | the two snooping YANG models without imports of `sonic-vlan`/`port`/`portchannel` | -- (those imports changed the generic config updater's behaviour and broke 7 sonic-utilities tests that run in the image build) |
| sonic-swss 0001 | `l2mcorch`, `l2mcmgrd` (with upstream's fix of the reviewed `memcpy` bug) | sonic-swss #3950 (draft), squashed |
| sonic-swss 0004 | `l2mcorch`'s count of a port's group members kept to the SAI members on its bridge port, router-port members included, and a port's members dropped with its VLAN membership and before its bridge port changes: without it a port that was a group member and a router port when its link dropped (the uplink, with UniFi's reserved groups) keeps a count with no member, and the next time it leaves its last VLAN the bridge port is refused, left admin down and reused -- the port learns nothing until a swss restart. With the mock test `L2mcOrchTest`. The driver finds it by its log string and otherwise waits for the bridge port (`bridgePortWait`) | -- ([`sonic.md`](sonic.md) §8.15; the same code is in #3950's head) |
| sonic-swss-common 0001 | the `schema.h` L2MC and MLD_L2MC table names | the schema part of sonic-swss-common #1093 |
| sonic-utilities 0001 | `config igmp-snooping …`, `show igmp-snooping …`, the MLD equivalents | sonic-utilities #4100 (draft), squashed |
| sonic-l2mcd 0001 | the daemon's own copy of the `memcpy`-from-`c_str()` bug (`l2mcd_sync.cpp`), which upstream did not fix | -- |
| sonic-l2mcd 0002-0007 | the receive path hardened: malformed packets dropped, counted and rate-limited in the log; the IGMPv3 and MLDv2 parsers held to the message length and the bytes received; a one-past read in the group state machine; one receive socket per port instead of one per resend | -- ([`sonic.md`](sonic.md) §8.13; fuzzed under ASan/UBSan/libFuzzer, the harness is in the kit) |
| sonic-l2mcd 0008-0009 | the querier election against an IGMPv2 router (its port learned as the router port) and queries from the VLAN's address, not 0.0.0.0 | -- ([`sonic.md`](sonic.md) §8.14; found live on the DX010) |
| sonic-l2mcd 0010 | l2mcd's per-packet debug lines kept out of syslog at the default level (they reached the remote log host at ~75 lines/s) | -- ([`sonic.md`](sonic.md) §8.14) |
| sonic-l2mcd 0011-0014, 0016 | a port a breakout re-creates keeps its own index, not another port's (0011); a closed port socket's event freed (0012); `mcgrp_stop_phy_port()` no longer reads and clears a membership it has just freed (0013); a report, leave or MLD done from a port the port db has no name for is dropped and counted instead of aborting the daemon on `std::logic_error` (0014, from l2mcd's core of 2026-11-15); the port db refuses a second name at a named index or a name at a second index, whose later delete freed a string still in use as a key, the fault under 0014's crash (0016). Built into `igmp-202511.20261116-6c8eb1cf7` (§3.3) | jasper-hou-micas/sonic-l2mcd-micas #8, #9, #10, #11, #13 ([`sonic.md`](sonic.md) §8.13, §11.25.3) |
| sonic-l2mcd 0015 | a static group's refresh keeps running when one of its ports stops, so the other static members no longer lapse 260 s later (the uplink's reserved groups, 2026-11-15); the refresh renews only a port that is up; the link-up replay no longer leaks. Built into `igmp-202511.20261116-6c8eb1cf7` (§3.3) | jasper-hou-micas/sonic-l2mcd-micas #12 ([`sonic.md`](sonic.md) §8.17) |
| sonic-l2mcd 0017-0018 | a VLAN numbered 2048 or higher is no longer taken for a tunnel port when one of its ports stops, which left a dead port entry per link-down and an ERR line per entry with every forwarded query (0017, the DX010's Vlan4094, 2026-11-16); `l2mcd_ctl`'s dump lines held to their buffer (0018). Built into `igmp-202511.20261116-6c8eb1cf7` (§3.3) | jasper-hou-micas/sonic-l2mcd-micas #14 (0017), #15 (0018) ([`sonic.md`](sonic.md) §8.18) |
| sonic-l2mcd 0019 | snooping held to spanning tree: l2mcd reads each port's kernel bridge port state (the AF_BRIDGE link messages on its netlink socket, and a dump at start), drops IGMP/MLD from a port that is not forwarding before parsing it, sends nothing out of one, takes a port that stops forwarding out of its groups and router-port entries (APPL_DB, so the chip's L2MC members, too), and makes no static member there until it forwards. Without it, a port l2d holds blocking became a router port and a group member, and l2mcd forwarded IGMP into and out of it: a neighbour without STP that has two links to the switch got its own queries and reports back (the DX010, 2026-11-25). A bridge without STP forwards on every port, so snooping without l2d is unchanged. Not yet in an image; built as a package for the running image, not installed | -- ([`sonic.md`](sonic.md) §11.43; fuzz-harness and VS tests in the kit) |
| sonic-l2mcd 0020 (0021 in `series-202611`) | l2mcd no longer aborts when a port that is the last member of some groups, and not of a lower one, stops (STP block, link down, VLAN leave): the AVL walk's re-search compared the items, not their keys (`common/avl.c`, `trav_refresh()`). 36 aborts on the DX010 in the night of 2027-01-01. Not in an image yet; the DX010's 202611 image of 2027-01-02 does not have it | -- ([`sonic.md`](sonic.md) §8.19; fuzz-harness and VS tested) |

**A VLAN held until spanning tree places it** -- two patches, ours:

| Patch | What | Upstream |
|---|---|---|
| sonic-swss 0006 | while CONFIG_DB `STP_EXTERNAL\|GLOBAL` `hold` = `enabled`, StpOrch makes an STP instance with no STP port at its start and publishes it (STATE_DB `STP_TABLE\|GLOBAL` `hold_instance`); `PortsOrch::addVlan` puts each new VLAN in it before it can have a member; a VLAN whose mapping goes returns to it; removing the row releases every held VLAN to the default instance. Stock orchagent makes every VLAN in the default instance, which forwards on every port, so a switch whose disunified-l2d is absent or late forwards every VLAN unguarded: a new image's first boot looped the LAN for five minutes that way (2026-12-03). The driver writes the row while l2d runs spanning tree, on any image (inert without the patch). Without the row nothing changes. With the mock tests `StpHoldTest`. Proven on the lab VS and on the DX010's first boot of the image with it (2026-12-03, §11.45.5); a storm at the release of the ports is still open there | -- ([`sonic.md`](sonic.md) §11.45) |
| sonic-swss 0007 | StpOrch reads the default STP instance on its own when the SAI refuses it together with the maximum. Not needed on the DX010 (its SAI answers both); on the VS no VLAN ever left its instance without it | -- ([`sonic.md`](sonic.md) §11.45.2) |

**Building 202511 with those in** -- not features, fixes the build itself
needed:

| Patch | What | Upstream |
|---|---|---|
| sonic-buildimage 0008 | swss-common, sonic-mgmt-common, sonic-gnmi and sonic-mgmt-framework built against libyang 3 (as master and 202605 do); with libyang-dev 1 and 3 both in the slave, the old rules let a compile meet the wrong one | sonic-buildimage #26165 (the symptom) |
| sonic-buildimage 0009 | the `libyang3-dev-done` ordering gate retired (nothing installs libyang-dev 1 any more) | master #27629 |
| sonic-swss-common 0002 | DefaultValueProvider on libyang 3, with the libyang 1 fallback kept | upstream `1431c3d` |
| sonic-mgmt-common 0001 | CVL on libyang 3 | sonic-mgmt-common #157 (`cdb612e`) |

**Port mirroring** -- one patch, ours:

| Patch | What | Upstream |
|---|---|---|
| sonic-swss 0002 | `SwitchOrch::querySwitchPortMirrorCapability` records `PORT_INGRESS/EGRESS_MIRROR_CAPABLE` as `true` when the SAI answers `set_implemented=false`, the same as the existing branch for a failed query. MirrorOrch and the CLI follow the rows, so the driver's existing SPAN path (`config mirror_session span add … both`) runs; a set the SAI really refuses is logged, not fatal | the gate: sonic-swss #3934 (202511: #4137) and sonic-utilities #4089 (#4204, #4323). The same false answer on Tomahawk-5 is **sonic-buildimage #28139**, with Broadcom's fix in SAI 15.2/14.3 -- trains that do not include the legacy-TH 13.2.1.x the DX010 runs; the proof that the legacy-TH SAI binds a port anyway (a `SAI_PORT_ATTR_INGRESS_MIRROR_SESSION` set pushed through ASIC_DB by hand answered `SAI_STATUS_SUCCESS` and `bcmcmd "mirror show"` listed it) is in [`sonic.md`](sonic.md) §11.9-11.10 and in the comments on #28139. Not proposed upstream: it defeats the query for every platform |

**Switch MAC ACL rules** -- one patch, a port of an open upstream PR:

| Patch | What | Upstream |
|---|---|---|
| sonic-swss 0003 | orchagent's outer `SRC_MAC`/`DST_MAC` matches (`<mac>` or `<mac>/<mask>`, sonic-acl.yang's `mac-addr-and-mask`) and a built-in table type `L2` (PORT/LAG; `SRC_MAC`, `DST_MAC`, `ETHER_TYPE`, `OUTER_VLAN_ID`), with the mock test `AclOrchTest.L2Acl_Mac_Matches`. The driver finds it by its error string and only then claims MAC rules | a reduced port of sonic-net/sonic-swss#2554 (open since 2022, approved, not merged) to 202511 |

### 3.2 Getting the image onto a switch

The build takes a Debian 12 x86_64 host with Docker, 16 cores, 64 GB and
about 120 GB of disk per platform, and 3-4.5 hours for the Broadcom images
([`sonic.md`](sonic.md) §8.6). The build id is `igmp-202511.<number>-<sha>`;
record it with the image and keep the `.bin` and its sha256 off the switch,
because the pipeline's redirects are rolling and a local build exists
nowhere else.

The install uses the kit's `sonic-upgrade.sh`, which SONiC's own
`sonic-installer` does not replace:

- `arm <image> <sha256>` installs the image beside the running one, keeps
  the running one as GRUB's default, carries the SSH host keys, the login
  user's `authorized_keys`, the static `mstpd`/`mstpctl` binaries, the
  driver's own files (disunified-l2d, its unit and hook, `/etc/sonic/disunified`,
  hostapd, the fan die helper: since 2026-12-03, [`sonic.md`](sonic.md) §11.45,
  so spanning tree starts from systemd on the first boot) and (for an
  on-switch bridge) the installed `.deb` into the new image's overlay, and
  boots the new image **once** under a 20-minute dead-man timer; if nothing
  confirms, the switch is back on the old image after the timer. **Use the
  script of the branch you install from**: an older `arm` does not carry l2d,
  and the first boot then runs without spanning tree until the bridge's
  first apply.
- `confirm`, run on the new image once it is checked, makes it the default
  and disarms the timer.
- **Installing deletes every image but the running one and the new one.**
  That is the image's own `install.sh`, not the script; the DX010's factory
  image went that way on the first install (only ONIE can put one back).
  `arm` names what an install will delete before it starts. Never run
  `sonic-installer cleanup`.

The arrival-day procedure for a DX010 is [`sonic.md`](sonic.md) §3; what the
first install on the hardware exposed (two failed boots and their cause,
the CPLD watchdog, the trace that found it) is §8.14.

### 3.3 Status on the DX010

- **Running since 2027-01-02: `igmp-202611.20270102-de3173f64`** (the 202611
  kit, `series-202611`), with `igmp-202511.20261203-0d916cddb` in the other
  slot as the way back (`sonic.md` §11.51.7). What follows is older.
- Running on 2026-12-28: `igmp-202511.20261203-0d916cddb`, with
  `igmp-202511.20261202-0d916cddb` in the other slot (`sonic.md` §11.45.5,
  §11.46-11.48). What follows is the state of 2026-11-16, kept for what each
  image brought.
- Running since 2026-11-16 (installed 20:31 UTC, confirmed 20:36 with bridge
  `6dbeab6`): `igmp-202511.20261116-6c8eb1cf7`, the image below plus
  sonic-l2mcd 0011-0018 and sonic-swss 0005. The buildimage commit is the
  one below, so only the date in the id differs; the MANIFEST kept with the
  image names the nine patches. The l2mcd and orchagent binaries in the
  image are the rebuilt packages' (compared by sha256 before the install).
  The install deleted the `42cccc87a` slot; the other slot is the image
  below, the fallback. CONFIG_DB was identical across the change (39
  tables). What the install showed, under the lock, the same hour:
  - **After the boot:** Vlan4094's seven reserved groups are in l2mcd
    (`ngroups` 7), in `show igmp-snooping groups` with PortChannel1, in
    ASIC_DB with an `L2MC_ENTRY` each, and in the chip with both uplink
    ports (`mc show`: ce0 and ce1 in each of the seven).
  - **0013, 0015, 0017** (an empty cage up for 15 s by MAC loopback, then
    down; the bridge running): its seven members came and went (ASIC_DB 14,
    then 7), l2mcd kept its pid, and `ngroups` stayed 7 where the image
    before went to 0. Eight minutes later: no `Group-DEL ... PortChannel1`,
    the uplink still in all seven groups, the VLAN's port list (`-c 5`) with
    no `(null)` entry and the cage once per list, and no `Interface not
    found for phy_port:16384` since the boot.
  - **0011, 0012, 0014, 0016** (an empty cage split, joined, split and
    joined; the bridge stopped): the cage kept its own index (4096 + N) with
    a new kif, its lanes took theirs, every other port's index, kif and
    event pointer were unchanged, and the log has no `delete2`, `Err
    kif_to_if`, refused add, unnamed-port drop or router-port delete. l2mcd
    kept its pid and there is no core. The bridge's reconcile restored the
    cage (1 of 32 ports); CONFIG_DB then differed only in the order of an
    ACL table's port list and in `dhcp_rate_limit` missing from the
    re-created port (a field the image's start adds, on 29 of 35 ports).
  - **sonic-swss 0005** (the test LAG of `sonic.md` §8.16 run again,
    2026-11-17 04:25 UTC, under the lock with the bridge stopped: two empty
    cages as a PortChannel in a test VLAN, the members' APPL_DB status
    written by hand). At the boot both uplink members were distributing
    before the groups were made, so nothing was made again there. On the
    rig: a group made with one member distributing sat on that port alone;
    when the second member started, orchagent logged `1 l2mc group members
    of PortChannel8 made again for its LAG members` and the chip listed
    both ports; the removal was clean. The case that failed on the image
    before (ITEM_NOT_FOUND, retried about five times a second) is gone.
    Made with both, then one stopped, brought back, and the other stopped:
    the chip's group followed the distributing set each time, and the
    removal with one member stopped was clean. No `mcast egress remove
    failed` or `rv:-7` in the run. After the teardown CONFIG_DB was
    identical (39 tables) and APPL_DB's and ASIC_DB's L2MC keys were equal;
    the bridge's restart changed 0 of 32 ports.
  - With the MAC loopback, `bcmcmd` port names shift when a cage is split:
    with cage 3 at 4x25G, `ce4` is Ethernet20 (cage 6), not Ethernet16.
- Before it, 2026-11-15 (installed 02:59 UTC, confirmed 03:07 with bridge
  `812503a`): `igmp-202511.20261115-6c8eb1cf7`, the image below plus
  sonic-buildimage 0014 (`linux-bcm-genl`: the SAI's sFlow sampling, which
  the unknown-unicast storm detection reads, `sonic.md` §11.24, proven live
  on it). The install deleted the `f2e25f54c` slot.
- Before it, 2026-11-14 (installed 22:49 UTC, confirmed 22:58 with bridge
  `c7d8a82`): `igmp-202511.20261114-42cccc87a`, the image below plus
  sonic-swss 0004 (the L2MC count, `sonic.md` §8.15, proven live on it) and
  sonic-buildimage 0013 (the SO-DIMM sensor limits). Its install deleted the
  `e53777446` slot (install.sh keeps two).
- Before it, 2026-11-06 to 2026-11-14: `igmp-202511.20261106-f2e25f54c`, the full series of §3.1
  (installed and confirmed 2026-11-06 06:50 UTC with bridge `cc276ad`;
  switch MAC ACL rules verified on it, `sonic.md` §11.7.8). It is the first
  image with sonic-swss 0003, sonic-l2mcd 0008-0010 and the fan floor
  (sonic-buildimage 0012) built in. Its other slot was
  `igmp-202511.20261102-e53777446`, the series through sonic-swss 0002
  (installed 2026-11-02; port mirroring verified on it, §11.10), which
  carried snooping until 2026-11-06. The image before that,
  `igmp-202511.20261101-22cac574e`, carried the full driver retest (§11.8)
  and was removed by the 2026-11-06 install (install.sh keeps two). Adopted as
  `USWF07D`, the bridge on the switch (§2). Every image the unit has run,
  with checksums and manifests, is kept on the deployment host.
- IGMP snooping: in the image, `l2mcd` shipped disabled, verified on the
  virtual switch with two test hosts (§8.14 V1-V7). **On the DX010
  (2026-11-03, §8.14 H2-H3):** the IGMP traps install, the Tomahawk-1 SAI
  accepts the per-VLAN snooping flag and programs a (*,G) group entry into
  the chip's IPMC table (`ipmc table show`, `mc show` and
  `show igmp-snooping groups` agree), and it **refuses optimised flood**
  (unknown multicast to the router ports only). H4 (traffic between two
  hosts) waits for test hosts cabled to the switch. The driver writes the
  controller's snooping settings (§8.10) behind **`options.igmp: on`**, off
  by default until H4 passes. **The DX010 runs with it on since 2026-11-05**
  (Clint, ahead of H4; deb `f0accd9`): VLAN 1 snooping, the reserved groups
  and three LAN groups in the chip, every reconcile quiet. Found live
  (§8.14): l2mcd queries from 0.0.0.0 although Vlan4094 has an address,
  wins the querier election against the gateway, and learns no mrouter
  port; the cause is l2mcd's query path, fixed by `sonic-l2mcd/0008` and
  `0009`, and its syslog flood by `0010` (§8.14). All three ran on the unit
  from 2026-11-05 20:37 MST, installed by hand into the l2mcd container,
  and are built into the image since 2026-11-06 (the same binary, sha256
  `1387c2e9…`): Ethernet0 the router port, the gateway the
  querier, the switch's group queries from the VLAN's address, no l2mcd
  lines to the log host at the default level.
- Upstream: #27355 and #26983 are carried unchanged and have run on a
  DX010; the confirmations were posted on both (2026-11-05). The mirror
  finding is on #28139 (comments of 2026-11-02 and 2026-11-03). Nothing is
  due there: all three are watched for a merge or a fix
  ([`prior-art.md`](../prior-art.md) §6).

## 4. What is not a patch

UniFi features that community SONiC lacks and the driver supplies
itself (also the MAC filter's count, 802.1X and the DHCP server, `sonic.md`
§11.18, §11.26, §11.13) work on any image:

- **RSTP, BPDU guard, edge ports and loop protection** run through
  **disunified-l2d**, a small daemon the driver installs on the switch
  (`l2d.py`, a systemd unit, mstpd built from source on the switch and
  carried across image installs by the upgrade script). It runs mstpd on
  the kernel `Bridge` and mirrors its port states into orchagent's stock
  `StpOrch`, one STP instance per VLAN; loop protection watches FDB moves.
  On by default, `options.l2d: off` opts out. [`sonic.md`](sonic.md) §11.5.
- **Rogue DHCP Server Detection and switch IP ACL rules** are the driver's
  own L3 ACL tables (`DUI_DHCP_GUARD`, `DUI_IP_ACL`): the tables through
  `config acl add table` / `remove table` (never `config acl update`,
  whose loader adds a drop-all rule), the rules as a diff of the
  `ACL_RULE|DUI_*` hashes in CONFIG_DB, orchagent's verdict read back from
  STATE_DB. [`sonic.md`](sonic.md) §11.7.

Switch MAC ACL rules are not one of them: they need orchagent's outer-MAC
match, which only the patched image has (`sonic-swss 0003`, §3.1); on any
other image they are refused with a log.
