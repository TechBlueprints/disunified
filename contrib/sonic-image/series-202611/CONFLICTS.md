# The 202611 series: what was ported, what conflicted, what was changed

The same patches as [`../series/`](../series/CONFLICTS.md) (202511), ported to
SONiC **202611**. That file has the reasons and the evidence of each patch; this
one has only what is different here. Patch numbers and file names are the same in
both, so a missing number is a patch 202611 does not need.

Each repository's directory has a `series` file. One without patches has a
`series` file holding only a comment: `build.sh` and `dry-run.sh` take a missing
file as "not ported yet".

State on 2026-12-29: written and checked on a Mac (`RELEASE=202611
../dry-run.sh`, `git am` on a fresh checkout of the base, the YANG tests below).
**No image has been built from it yet**, and nothing here has run on a switch.
The 202511 series stays the one to build until a 202611 image is confirmed.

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

## The other repositories

Their sections are written with their series.
