# The 202611 series: what was ported, what conflicted, what was changed

The same patches as [`../series/`](../series/CONFLICTS.md) (202511), ported to
SONiC **202611**. That file has the reasons and the evidence of each patch; this
one has only what is different here. Patch numbers and file names are the same in
both, so a missing number is a patch 202611 does not need.

Each repository's directory has a `series` file. One without patches has a
`series` file holding only a comment: `build.sh` and `dry-run.sh` take a missing
file as "not ported yet".

State on 2027-01-02: image `igmp-202611.20270102-de3173f64` was built from this
series, every patch of it (all four images, [`../README.md`](../README.md), "202611
on the virtual switch"). The virtual switch ran it through the kit's tests and an
upgrade from 202511 with both ways back. The image before it,
`igmp-202611.20261229-5e4a038e9`, lacks sonic-swss 0008 and has an earlier line in
0006. **No 202611 image has run on a switch.** The 202511 series stays the one to
build until one is confirmed on hardware.

## sonic-buildimage

Base: 202611 at `c0c54000eaa2` (2026-12-23). 15 patches; 0008 and 0009 dropped.

| Patch | Verdict on 202611 |
|---|---|
| 0001 | kept, changed: three textual conflicts, the container moved to trixie (below) |
| 0002 | kept, same change |
| 0003 | kept, one hunk fewer: `ENABLE_TRANSLIB_WRITE` (below) |
| 0004 | kept, same change. 202611's orchagent still makes the streaming-telemetry query at start (`orchdaemon.cpp`, `HFTelOrch::isSupportedHFTel`), sairedis still reads both `sai.profile` keys (`syncd/VendorSai.cpp`), the Arista 7060CX still sets them and the Seastone profiles still do not |
| 0005 | kept, same change. `platform_asic` still says `broadcom` for the DX010 and `one-image.mk` still leaves the legacy-TH modules out. The patch names no SAI version: on 202611 the legacy-TH SAI is 13.2.1.141 (13.2.1.100 on 202511) and the XGS SAI 16.1.0.0.0.0.2.4 (14.3). The modules' source is still in this repository (`saibcm-modules-legacy-th`; the XGS one became a submodule) and is packaged for the 6.12.94 kernel |
| 0006 | kept, same change. The release moved LLDP and UDLD to a trap group of their own on queue 3 (#29497); `l2mcd_group` is on queue 1 and shares nothing with it |
| 0007 | kept, same change: sonic-net/sonic-buildimage#27355 is still open at the head the patch was taken from (`748ad3bb4c40`). pmon now installs every wheel in the platform directory with `--no-deps --no-index`, which this one satisfies |
| 0008, 0009 | **dropped**: in the release (proof below) |
| 0010 | kept, same change, **for another reason** (below) |
| 0011 | kept, same change: #26983 is still open at the head the patch was taken from (`894c85517024`) |
| 0012, 0013, 0015-0017 | kept, same change. No file they touch changed between the two bases: nothing in `device/celestica/x86_64-cel_seastone-r0`, `services/fancontrol` or the DX010's package files did |
| 0014 | kept, one path: `opennsl-modules.install` puts the modules under `6.12.94+deb13`, not `6.12.41+deb13`. `dry-run.sh` holds every line of that file to the release's kernel, because a module installed for another kernel breaks nothing in the build and is just not found on the switch |

### 0001-0003: still three patches

Folding them would hide what is Micas Networks' (0001, their authorship) and what
is ours (0002, 0003), and would make the two releases' series differ in shape for
no gain. 0001's conflicts were each two additions at one place: `.gitmodules`,
`rules/config` (beside `INCLUDE_REDFISH`) and `sonic-device_metadata.yang` (beside
`container bmc`).

The container follows 202611's own to **trixie**. docker-stp, which it is modelled
on, is there, and so is every container the image installs; bookworm is left with
its base images, `docker-sonic-mgmt` and `docker-sonic-vs`. In 0001 that is:

- the base image, `SONIC_TRIXIE_DOCKERS` and the debug image's packages;
- no `libpython3.11`: trixie has only 3.13, and nothing in the container uses it.
  docker-stp still names it, but `INCLUDE_STP` is off by default, so that image is
  not built;
- the `rsync_from_builder_stage()` macro instead of a copy of the line it holds;
- `/usr/bin/supervisor-proc-exit-listener-rs` with `PROCESS_STATE_FATAL` among its
  events, as every other container has since #27943.

0003 loses the hunk that turned `ENABLE_TRANSLIB_WRITE` back off. On 202511 the PR
switched it on against the release's default; 202611 has it on itself. **So this
image accepts gNMI translib writes and ours for 202511 does not.** Left at the
release's default.

### 0008 and 0009: the proof

0008 moved four packages to libyang-dev 3 because libyang 1 and 3 were built side by
side; 0009 retired the gate that ordered them. #27629 (`d7bb82da9`, in the base)
removed libyang 1. In the base's tree:

- no `rules/libyang.mk`, no `rules/libyang3-dev-done.*`, and no rule names a
  libyang 1 package or the gate;
- `sonic-swss-common` (`rules/swss-common.mk:12`) and `sonic-mgmt-common`
  (`rules/sonic-mgmt-common.mk:6`) depend on `$(LIBYANG3_DEV)`, and their pinned
  sources hold the libyang 3 ports (`1431c3d`, `cdb612e`);
- `sonic-gnmi` (`rules/telemetry.mk`) and `sonic-mgmt-framework` do not name
  libyang, but depend on `sonic-mgmt-common`, and installing a package in the slave
  installs its `_DEPENDS` first (`slave.mk:1092`). There is one `libyang-dev` left to
  get, so the order no longer matters.

`dry-run.sh` checks all of it in its 202611 mode.

### 0010: why it is still here

On 202511 it was needed to build: a model importing `sonic-vlan` changed what the
generic config updater's libyang 1 walk reported, and 7 sonic-utilities tests failed.
On 202611 that walk is libyang 3's (#26584), and the reason is gone. Run on a Mac with
libyang 3.12.2 and its Python bindings 3.1.0 built from source with the release's own
patches, `swsscommon` stubbed:

| Tests | No snooping models | Without 0010 | With 0010 |
|---|---|---|---|
| sonic-utilities `gu_common_test`, `patch_sorter_test` | 286 pass | 286 pass | 286 pass |
| sonic-yang-models `yang_model_tests`, `yang_model_pytests` | 1094 pass | 1094 pass | 1094 pass |

It stays for what the references do on a switch. The driver writes the snooping rows
itself, not through YANG. With the references, one row naming a port or a VLAN that is
not there makes `sonic_yang` refuse the whole configuration ("Invalid leafref value"),
and with it every command that loads it, a breakout among them; with 0010 the
row does nothing. The same set-up showed both. The driver's breakout plan is also
written for a switch where no reference ties those rows to a port
(`internal/drivers/sonic/breakout.go`): with them, `config interface breakout -f`
would delete the rows too.

Dropping it is a choice for later, with a breakout of a port in a snooping VLAN run on
the virtual switch first.

## sonic-swss

Base: `77f2a9c663ed` (2026-12-20), SAI headers v1.19.2. 8 patches: the same seven, and
0008, which 202511's series does not have. All eight are in the image of
2027-01-02 (the one of 2026-12-29 has the first seven). The mock tests pass 1657 of
1657 with the seven and 1662 of 1662 with 0008 (the unpatched base 1641: the
difference is the series' own tests).

| Patch | Verdict on 202611 |
|---|---|
| 0001 | kept, changed where the release forced it (below) |
| 0002 | kept, same code. The capability query it answers came with sonic-swss#3934; the legacy-TH SAI still has to be asked on the switch whether it now says yes |
| 0003 | kept, same code. New in the release: `withMatch()` leaves out a match field the SAI reports as not creatable. Whether the legacy-TH SAI reports `SRC_MAC` and `DST_MAC` as creatable is not known until the switch runs it |
| 0004 | kept, same code. The counts are copied before the release's new "member already gone in the SAI" path in `removeVlanMember()`, so that path is covered |
| 0005 | kept, **changed**: in the release a LAG member SET waits while the port is still in a VLAN, and the 202511 patch would have taken the LAG's group members out of the chip and made them again on every pass of that wait. It leaves them alone while the port waits (test `PortWaitingToJoinTheLagLeavesTheMembers`) |
| 0006 | kept; since 2027-01-01 in the form posted upstream (below) |
| 0007 | kept, same code: stporch did not change between the two bases |
| 0008 | **new** (2026-12-31), in the image since 2027-01-02 (below) |

**0006 is the form posted upstream** (sonic-net/sonic-swss#5365) since 2027-01-01. Until
then it differed in one condition: `removeVlanFromStpInstance()` noted a VLAN as held when
the target was the hold instance, which is also true for null and null when there is no hold
and no default instance is known; the posted form asks whether a hold exists. The image
built on 2026-12-29 has the earlier line, which moves nothing wrongly and cannot be reached
with 0007 in place. The posted test does without an `L2mcOrch`.

**0008.** `addStpPort()` makes a bridge port for a port that has none, and a state that
came after the port's last VLAN left one that nothing removed: the port could then not
be deleted, and `config interface breakout` gave up after 60 s. PortsOrch now removes a
bridge port that no VLAN member holds when it removes the port or the LAG, and StpOrch
removes it with the last STP port. The code is that of the form written for upstream
(`pr/stp-stray-bridge-port-202611`, on `0c99048e648a`); only the test file met a
conflict, beside 0006's tests. The fault is in 202511's code as well, whose series is
left as it is. With 0008 the mock tests on this tree pass 1662 of 1662 (2027-01-01), and
the virtual switch's results are in `docs/drivers/sonic.md` §11.51.3. The driver's own
wait before a breakout stays, for the images without 0008.

**0001.** `saihelper.cpp` queries `SAI_API_L2MC` into `sai_l2mc_api` itself now (the P4
multicast manager), so l2mcorch uses that pointer and the patch's own
`sai_l2mc_entry_api` is gone. `doVlanMemberTask()` removes the bridge port when its
reference count is zero; that condition is kept, with the patch's retry of a
refused removal. `l2mcmgrd` takes `$(ASAN_SOURCES)` like the other daemons.
`removeVlan()` and `removeVlanMember()` ask l2mcorch only if there is one, because
the release's mock tests remove VLANs without it. The release's opt-in Bazel build
lists sources by hand; its `BUILD.bazel` files are not updated for l2mcorch or
l2mcmgrd.

## sonic-swss-common

Base: `4e6e5e1f4731`. 0001 (the table names) kept, same content. **0002 dropped**:
the libyang 3 port (`1431c3d35716`) is an ancestor of the base.

## sonic-utilities

Base: `e01741e37867`. 0001 kept, two conflicts from upstream refactors:
`config/vlan.py` (the VLAN commands take a namespace and read `db.cfgdb`; the
snooping checks in `vlan del` and `vlan member del` read the same connector) and
`debug/main.py` (the Quagga branch is gone; `debug igmp-snooping loglevel` follows
the FRR group). The command walk goes from 1236 to 1292 commands: 56 added, none
lost or changed.

A defect the patch carries on both releases, not fixed here: with
`SONIC_CLI_IFACE_MODE=alias` the static-group and mrouter commands raise
`TypeError` (eight calls to `interface_alias_to_name()` lack the `db` argument).
The default naming mode is not affected.

## sonic-sairedis

Base: `18d5724e4df8`. 0001 kept, same code. The release starts syncd with `-G`
(per-object counter discovery) on Broadcom, and with `-G` the release polls a split
cage's lanes by itself, so the patch does nothing by default. It stays for the way
back: `-G` makes syncd stop when one object of a counter group reads no counter
(sonic-net/sonic-buildimage#31977), and the way out of that is
`DEVICE_METADATA|localhost` `enable_per_port_counter_discovery` = `false`, where the
unpatched code leaves the lanes unpolled again. Whether a Tomahawk-1 has such an
object is a first-boot check on the switch.

The patch's unit test was changed after that image was built: it left
`mock_queryStatsCapability` and `mock_bulkGetStats` cleared, and the tests after it
count on the mocks the tests before them set (on master the rest of
`unittest/syncd` crashed). It now puts back the three mocks it replaces: 251 of 251
on the base, 267 of 267 on master `851918f6f256`. `syncd` itself is the same, so
the image's is the series'. The 202511 series still has the test as it was.

## sonic-mgmt-common

Base: `cfca79172dd2`. **No patch**: 0001 (`cdb612efcf68`) is an ancestor of the base.

## sonic-l2mcd

Base unchanged (`651a13bdf036`; the daemon's repository has nothing newer). 0001 to
0019 are byte for byte the 202511 ones. **0020 is new**: `l2mcd_mld_port.c` set a
record pointer from the address of the whole array, which GCC 14 on Debian 13
refuses by default (`-Wincompatible-pointer-types`); the address is the same
without the `&`. **0021** (2027-01-02) is the 202511 series' 0020, byte for byte.
