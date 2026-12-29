# `breakout` -- a split cage as its own UniFi switch

Status: **built 2026-11-14 with `sonic` as the parent, adopted live on the
DX010 on 2026-11-16** (§16.10). The Arista is the second parent since
2026-11-15 (§7b as built), adopted live on 2026-11-17 (§0).

**Port numbers:** since 2026-11-25 the cable is port **1** and the lanes are
ports **2-5**. The sections written before that day say ports 1..4 for the
lanes and 5 for the cable; read them so.
The design discussion and the capture that decided it are
[`docs/breakout-lag.md`](../breakout-lag.md) (§6, the lane switch; §6.6-6.7,
the controller placing a stub lane switch from our own bridged switch's
report; §6.8, what this build decided). §0 is what was built and where it
departs from the spec of 2026-11-02 below it (§1-§13, kept as written, with
"as built" marks where §0 changes them). The facts it rests on are cited
back to the note, the captures and the code.

## 0. As built (2026-11-14)

**Code.** `internal/devicemodel/lanes.go` (the contract, neutral),
`internal/drivers/breakout` (the child), `internal/drivers/sonic/lanes.go`
plus the lane scope in `control.go`, `model.go`, `collector.go` and
`breakout.go` (the parent), `internal/drivers/arista-eos/lanes.go` plus
the scoped `plan()` in `apply.go` (the second parent, §7b),
`internal/config` (the entry's rules),
`cmd/disunified/main.go` (the attachment and the registry).

**Retired on a join since 2026-11-18 (§16.13).** A cage the parent reads
as one port on four collects in a row over two minutes stops its lane
switch; an automatic one is detached, forgotten in the controller by its
exact MAC and its state directory removed (a manual parent's, or one with
no controller API, and a declared one are stopped only).

**Automatic since 2026-11-16 (§16).** Every split cage of a parent gets a
lane switch by itself, named `<parent>-cage<N>`, unless the parent's entry
says `lane_switches: off` or the file declares one for that cage (below; a
declared one wins). `cmd/disunified/lanes.go`: a watcher per parent looks
at `SplitCages()` every 15 s and starts a child through the same `runOne` a
declared entry uses. An automatic child starts **unattached**: it informs
as a pending `USFXG`, reports the lanes, and writes nothing (`ApplyPorts`,
`PlanPorts` and `EnsureVLANs` refuse while the parent has no attachment for
its MAC). Its loop calls `AttachLaneSwitch` when the adoption handshake
completes (`OnConnected`, before the seed and the first push) and
`DetachLaneSwitch` on the controller's `setdefault` (`OnUnadopted`, new in
`informloop`). An automatic child whose state file is adopted is attached
and started before the parent's loop starts, for the reason given below
for declared ones. **Since 2026-11-17 the bridge asks for that adoption
itself** (§16.12): a pending automatic lane switch whose parent is adopted
is adopted through the controller's API by its exact MAC, so a split cage
ends as an adopted lane switch with nobody clicking Adopt. A Forget is
followed by another adoption while the cage stays split (§16.12);
`lane_switches: manual` is the old rule.
**Adopted live on the DX010's cage 3 on 2026-11-16**:
§16.10 is the run, what it found (the controller refuses every save of the
parent over a stale forced lane speed and over a shared address; a Forget
arrives as `_type: setdefault`) and the departures from the spec.

**Declared in the parent's file, attached by main.** A lane switch is a
config entry with `driver: breakout`, `options.parent` (another entry of
the same file, not a lane switch) and `options.cage` (1..99), no
`url`/`ssh`, `model` defaulting to `USFXG`; at most one per cage, and not
on a port the parent's `children:` already names (`config.Load`). `main`
opens the parent, then -- **before the parent's loop starts** -- calls
`AttachLaneSwitch(cage, {MAC, Name})` for every lane-switch entry naming it,
and registers the opened parent under its config name
(`devicemodel.RegisterOpened`). The spec had the child attach itself from
its own `Open`; that loses a race: the parent's first apply could run
before the child opened and write the cage's intent over the lanes on every
bridge restart. Attached by main, the parent's very first plan already
leaves the lanes alone. The child's `Open` finds the parent by name
(`devicemodel.OpenedDevice`) and fails with a reason until it is there;
main's start retry (15 s doubling) brings it up.

**A declared entry stays attached whether or not it is adopted, and a
Forget does not detach it (decided 2026-11-16, register item 4).** The
automatic path is gated by the adoption because nothing but UniFi gives
its consent; a declared entry is the operator's consent in the file, and
the file is still there after a Forget. Making it adoption-gated (the
declaration fixing only the name, MAC and options) was the alternative.
It was not taken because the smaller change leaves no state that UniFi
cannot end: the one state in which nobody applies the lanes' settings is a
declared lane switch that is pending (never adopted, or forgotten), and
there the lane switch is pending in UniFi under the same MAC, so Adopt
gives the lanes their settings again; removing the entry gives the lanes
back to the parent. What it gained from the automatic path:

- **The hand-over's reset to Auto.** A declared lane switch owns its cage
  from the start, so the parent reports the cage as QSFP28 from then on,
  and a forced lane speed with a FEC left on the parent's port (from the
  cage's time as a fold) makes the controller refuse every save of the
  parent (§16.10 item 1). `attachLaneSwitches` hands each attached entry
  to its `declaredLane` hooks (`cmd/disunified/lanes.go`), which run
  `unifiapi.CageToAuto` for the cage's port off the start's path (a start
  must not wait on the controller's API) and again when the controller
  adopts the lane switch (its `OnConnected`), with the same log lines as
  the automatic path (`handOverCage`). Not run in `-collect-once`.
- **A Forget is logged, not acted on**: `lane switch <name> (<MAC>) was
  forgotten in the controller and stays attached to port <N>: the config
  file declares it, so the lanes stay its own and nothing applies their
  settings until it is adopted again (remove its entry from the config file
  to give the lanes back to this device)`. The session drops the push as
  for any device (§16.10 item 4), so the lane switch writes nothing.

Fixture-tested only (`TestDeclaredLaneSwitchHandOver`,
`TestDeclaredLaneSwitchWithoutAPI`, on the DX010's split-cage capture):
the DX010's one split cage carries the adopted automatic `dx010-cage3`,
and a live run needs a second split cage with a declared entry, its port
forced to 25G with FC-FEC from the parent's drawer while it is a fold,
then the bridge restarted with the entry: the `set to Auto` line at the
start, a drawer save on another port of the parent passing, and a Forget
of the lane switch logging the line above with the lanes left alone.

**Identity.** The MAC is `options.mac`, else
`devicemodel.LaneSwitchMAC(parent MAC, cage)`: the parent's MAC with the
locally administered bit set and the multicast bit clear in the first
octet, the cage in the last (DX010 cage 2 from a parent `xx:..:yy` is
`(xx|02):..:02`). main computes it for the attachment and the child
computes the same default for itself (`options.mac`, which main sets for an
automatic child, else the same derivation from the parent's MAC in the
view), so the parent's report and the child's inform agree; a child whose
cage is attached to a different MAC does not answer. (Until 2026-11-16 the
child read its MAC back from the parent's attachment and did not answer
without one; an automatic child has to answer before it is attached.) The serial is the MAC's digits like every bridged
device's (`device.SerialFor`, `CLAUDE.md` §5). Hostname = the child's config
name; model string "Lane switch", SKU the cage's mode (`4x25G[10G]`);
version the parent's. Address: a link-local one of its own,
`169.254.<1 + MAC octet 5 mod 254>.<MAC octet 6>`/16 on `eth0`
(`breakout.Address`, returned by `AddressReporter` too). Until 2026-11-16
it reported the parent's address, as the stub that was placed did; live,
that made the controller refuse every save of a parent with static IP
Settings (`api.err.StaticIpAlreadyUsedByDevice`, §16.10). **Why the controller
places it:** the parent reports the child's MAC in the cage's MAC table and
the child as the cage's LLDP neighbour (`Child` set, so never the parent's
uplink), the two entries the 2026-11-02 run proved place a device with no
other trace on the LAN, either one alone (`docs/breakout-lag.md` §6.6.1).

**Reading.** The parent keeps each split cage's lanes as ports of their own
beside the fold (`cagePort.lanes`, `buildPorts`): state, speed, counters,
FEC, MTU, VLAN, the host's LLDP neighbour, and -- through the same
interface-keyed helpers the fold uses -- LACP (`setLACP`), l2d's STP state
and faults (`l2Ports`), the storm and DHCP-rate counts, DHCP guard drops,
the FDB entries learned on each lane (`laneMACs`; a lane aggregate's on its
lowest member) and a lane-to-lane mirror. A lane's `SpeedCaps` are its
STATE_DB `supported_speeds` (the DX010's 25G lanes: 1000,10000,25000 --
what portconfig checks), else the mode's speeds; its media is SFP28 for a
lane whose fastest speed is 25G (at 10G too: the controller takes a FEC at
25G only from an SFP28, `docs/breakout-lag.md` §7), QSFP28 at 50G (the
Flex XG drew a 50G lane as a QSFP tile, §6.6.3 of the note). Since
2026-11-18 a lane switch's lane is SFP28 at 50G too and claims the other
split modes' lane speeds (§16.15). `Lanes(cage)` hands the child those ports, the folded
cage, the parent's `System`, `VLANs`, its LLDP chassis id
(`LLDP_LOC_CHASSIS`), the mode, the cage's admin state and the attachment.
The child's `Collect` is that view, no device read; it errors while the
cage is whole (not split), while nothing is attached, and when the parent's
snapshot is older than `options.max_age` (default 3 min: the parent is not
answering, and its last snapshot would be frozen numbers).

**The child's snapshot** (`breakout.Snapshot`): ports 1..N the lanes; N+1..4
empty slots (a 2x50G cage) with no interface, not present, reserved for
the lanes' return (§16.15); port 5 the cable: up while the lane switch is
attached and the cage enabled on the parent (since 2026-11-18, §16.15;
before, when any lane was), at the cage's native speed (the highest of its
`SpeedCaps`, 100G on the DX010) and claiming only that, counters and FEC
counters summed, the cage's module, the parent as its LLDP neighbour
(chassis id the parent's own, system name its hostname, port id the cage's
interface), the uplink hint. Names: lane alias (`Eth2/1`), the cage's alias
for port 5, the device `"<parent hostname> <cage alias>"`. Claims: the
parent's LACP, FEC, jumbo and storm control, `AggregateSessions` at most 2
(four lanes), `MirrorSessions` at most 1; nothing switch-wide.

**Writing.** `ApplyPorts`/`PlanPorts` on the child pass the lanes'
`PortDesired` (Index = lane) to the parent's `ApplyLanes`/`PlanLanes`;
port 5's settings are dropped (logged once when they ask for anything) and
a mirror whose source is not another lane is refused with a note.
`EnsureVLANs` is the parent's, `ApplyTimeout` the parent's budget,
`SwitchesJumbo` the parent's. On SONiC `ApplyLanes` is the parent's own
plan with a **lane scope** (`planFor(cage, ...)`): the ports are the lanes,
the PortChannel of the child's aggregate `lag` is
`PortChannel<100*cage+lag>` and its mirror session `dui<100*cage+lane>`;
state, name, VLANs, FEC (the module FEC where the push says auto), MTU,
storm control, the aggregate (create, MTU, fast rate, min links, the VLAN
move, the ACL unbind) and a lane mirror run through the same routines as a
cage's; the batch is followed by the ACL rebind and the IGMP reserved
groups, as `ApplyPorts`' is. A lane speed is forced on that lane only and
must be one it runs, or one of another split mode, which re-splits the
cage (§16.15); auto leaves it at what it runs. The plan refuses a
lane plan whose interfaces no longer match CONFIG_DB (the cage changed
since the collect).

**Who writes what on a split cage with a lane switch ("owned").**

| | the lane switch (child) | the cage on the parent |
|---|---|---|
| admin state | each lane | disabled = every lane down; while it is, the child cannot bring a lane up (`LaneView.CageDisabled`) |
| speed | a lane speed on its lane; a lane speed of another split mode re-splits the cage (4x25G to 2x50G and back, §16.15) | **split and join only** (and the module rule of sonic §10.9, kept while the module runs that many ports): a cage speed the current mode runs writes nothing, so it never undoes a lane speed; since 2026-11-18 a cage speed of another split mode writes nothing either, with a note (between split modes the lane switch decides) |
| name, VLANs, FEC, MTU, storm control | each lane | not applied (one note per push) |
| aggregate, mirror | between its lanes | the cage's own not applied; a join removes the child's first |
| STP port settings (edge, BPDU guard, loop protection), isolation, port security, egress limit, LLDP-MED | -- | **the cage's, on every lane, as before**; for STP on every bridge port the lanes make, a lane aggregate included (§14.4) |
| VLAN creation | -- (`EnsureVLANs` is the parent's; `EnsureLaneVLANs` makes the child's list at the lanes' MTU) | the parent's |
| VLAN MTU | the child's own VLANs (those the parent's push does not list), from the lane plan | every VLAN, from the cage plan; each VLAN at the lowest MTU of the pushes that list it (sonic.md §11.29.4) |

The VLAN MTU row was "the parent's" until 2026-11-15. A VLAN only the
child listed then got its MTU in CONFIG_DB at creation, but its netdev
stayed at 9100 and a jumbo flip never reached it (§7, sonic.md §11.29.4).

The STP-and-port-features row and VLAN creation depart from the spec
(§5.4), for a code reason: those settings are computed switch-wide from the parent's own ports -- l2d's
per-port intent is the parent's cages' in `l2.go` (`l2SetPorts`, rebuilt
from every port at once: each bridge port a cage's interfaces make, a lane
aggregate included, takes the cage's settings), the isolation group and the static FDB entries from
every isolated or secured port -- so a lane scope would have to rebuild the
whole set from two loops' pushes. The child claims none of them, so the UI
offers none on the lane switch. Moving them to the child is open (§14).

**A join, a re-split, a split.** A cage speed that changes the mode of an
owned cage first removes the child's aggregates (`member del` on each lane,
the PortChannel's VLANs, the ACL tables rebound without it, `portchannel
del`: sonic.md §11.25) and lane mirror sessions in the
same batch (`dissolveLanes`), then breaks out; the new lanes (or the joined
cage) take the cage's whole intent from that plan, as on any breakout, and
the next cycle hands them to the child again if they are still split. The
child of a joined cage stops answering, and the controller shows it
disconnected and keeps its placement (a placement outlives the report,
§6.6.1 of the note) until it is forgotten: since 2026-11-18 by the bridge
itself for an automatic one, a few minutes after the join (§16.13). A split of a cage whose child is
attached gives the lanes the cage's intent; the child then seeds the
controller from them at adoption.

**Aggregates the plan does not own.** Each scope owns its own range: the
parent's plan PortChannels below 100, a lane plan its cage's 100*cage+1..99.
A lane in any other PortChannel (a lane switch's on a cage no longer
attached, the parent's own, one made by hand) is left in it: no member
del, no VLANs, no MTU, with a note. So a lane switch's aggregate survives
its config entry being removed while it has members, and the operator
removes it by hand (or re-adds the entry and removes it from the UI). An
empty one the driver made, in the lane range of a cage with no lane switch
attached, is the parent's plan's to delete (§7c, since 2026-11-15); any
other orphan outside the plan's range is never deleted.

**One write at a time.** The child applies from its own loop, beside the
parent's: `lockApply` (a one-slot semaphore that gives up with the
caller's context) serialises `Collect`, `ApplyPorts`, `ApplyLanes`,
`EnsureVLANs` and `ApplyDevice` on the SONiC collector, so two plans never
interleave their batches and a collect never reads a batch half done.

**Tests (real captures only).** The parent is the DX010 as captured on
2026-11-07 with cage 2 split to 4x25G
(`sonic-igmp-202511.20261106-f2e25f54c/collect-4x25g.txt`); the push is the
controller's own for a Flex XG with ports 2-4 marked Aggregate
(`controller-10.6.109/system_cfg-flexxg-aggregate.txt`, 2026-11-02).
`internal/drivers/sonic/lanes_test.go` (the view, lane settings, the
owned cage, the aggregate and the join, an unowned lane aggregate, the
lock), `internal/drivers/breakout/breakout_test.go` (the snapshot at 4x25G
and, after a real 2x50G re-split through the parent, at 2x50G; stale,
whole and unattached; the push through the parent; options), the
replay `internal/informloop/replay_breakout_test.go` (the aggregate push
through a child loop onto the parent, both loops' next cycle writing
nothing, the join through the parent's loop, the first-push hold), the
child's payload in the wire contract and shape tests
(`internal/device/contract_breakout_test.go`, `TestLaneSwitchPayload`), and
`internal/config/lanes_test.go`.

What the replay showed about the real push: it names the aggregate `lag=1`
(the controller's aggregate number, not the lowest member's index: the
lane PortChannel is `PortChannel201`); it carries no VLAN keys for ports
without an override, so lane 1 and the aggregate are Allow All; and its
`fec=cl-91` on the members is refused with a note, because the DX010's 25G
lanes support `none,fc` only (STATE_DB `supported_fecs` in the capture).

## 1. What it is

A split cage of a bridged switch (the DX010's QSFP28 cage broken out to
4x25G or 2x50G) is presented to the controller as a second adopted device:
a five-port UniFi switch (`USFXG`, the Flex XG profile) whose port 5 is the
breakout cable itself, marked as the uplink, and whose ports 1..4 are the
lanes. The controller places it under the cage because the parent's inform
reports its MAC there (`docs/topology-placement.md`, the 2026-11-02 fact).
From then on everything the controller can do to a switch port it does to
the lanes -- state, name, VLANs, speed, FEC, storm control, STP port
settings, a mirror between two lanes, and **an aggregate**, which is the
case that started this: three lanes to one LACP partner become an ordinary
UniFi aggregate on the lane switch, built by the parent driver's existing
LAG path on the lane interfaces. Nothing is detected; the operator decides
in the UI, as on a UniFi switch.

The child has no device of its own. It is a view over its parent's latest
snapshot and a caller into its parent's plan, **in the same process as its
parent, wherever that process runs** (Clint, 2026-11-03: it must work for
every switch, in the container and on the box alike). The bridge has two
deployments (`CLAUDE.md` §4, `docs/drivers/sonic-running.md`): the one
container on the Podman host, whose `config.yaml` lists the Arista, the
Proxmox nodes, the PDU, the UPSes and the Podman host; and the DX010's
bridge on the switch itself, whose `/host/disunified/config.yaml` lists
that one device. Both are the same binary reading the same file format
(`runConfig`: one goroutine per entry), so a child is one more entry in
**whichever file holds its parent**: the DX010's lane switches are declared
on the switch, the Arista's in the container. Nothing crosses a process
boundary; a child whose parent is not an entry of its own file fails to
open with a message that says so (§5.3).

Parents in this build: `sonic` (the DX010) and `arista-eos` (the 7160, whose
capture already holds a split cage); each implements the one contract of
§6, and the child driver is the same for both. Not in this build: a lane
switch that appears by itself when a cage splits (§12), MLAG, a bundle
across two cages (that is a UniFi aggregate of the two cages on the parent,
which exists).

## 2. Config

```yaml
devices:
  - name: core-1
    driver: sonic
    ssh: admin@192.0.2.10
    …
  - name: core-1-cage2
    driver: breakout
    options:
      parent: core-1        # the config name of the device whose cage this is (required)
      cage: 2               # the parent's front-panel index of the cage (required)
      # mac: "02:…"         # optional; default derived from the parent's MAC (§4)
    # model: defaults to USFXG for this driver; url/ssh/auth not used
    control:
      ports: all            # the usual scope; off = report only
```

`internal/config`: `driver: breakout` needs `options.parent` naming another
entry in the same file and `options.cage` a positive integer, and needs no
`url`/`ssh`/`auth` (today an entry without `url`/`ssh` is not opened at
all, `cmd/disunified/main.go` `runOne`: open the driver whenever `driver`
is set). `model` unset becomes `USFXG` for this driver (today `""` becomes
`auto`, which would rank a 4xSFP28+1xQSFP28 layout against the catalogue
and land somewhere else). `children:` on the parent is **not** needed: the
child registers itself (§5.3). *(As built: main attaches it, §0.)*

One child per cage; two entries naming the same parent and cage are a
config error. A child whose parent entry is a `breakout` itself is a config
error.

## 3. What the controller sees

The snapshot the child reports each cycle (`Collect`), built from the
parent's last snapshot through the `LaneProvider` contract (§6), never from
a device read of its own:

| Port | What | Fields |
|---|---|---|
| 1..N (N = 4 for a 4-lane mode, 2 for a 2-lane mode) | the lanes, in SONiC interface order | every per-lane field the parent collects: `Up`, `Enabled`, `SpeedMbps`, `FullDuplex`, `MTU`, `Counters`, `Health` (link changes, FEC counters), `FEC`/`FECConfig`, `FECCapable`, `AutoNeg`/`AdminSpeed`, `VLAN`, `STPState`/`STPRole`/`STPPathCost`/`BPDUGuard`/`STPEdge`/`STPOperEdge`, `StormCtrl`, `Neighbor` (the host on that lane), `MACs` (the FDB entries on that lane), `LAG`/`LAGID`/`LACP` (§5.2), `MirrorFrom` (a lane mirrored onto this lane), `Media` SFP28 whatever the lane runs (since 2026-11-18; a 2x50G lane was QSFP28 before, §16.15), `SpeedCaps` = the speeds the lane runs (SONiC: STATE_DB `supported_speeds`, else the mode's; EOS: the one speed the cage's lanes run, §7b) **and** the lane speeds of the cage's other split modes, which a forced one re-splits the cage to (§16.15; on the DX010 a 4x25G lane claims 1000, 10000, 25000, 50000 and a 2x50G lane 10000, 25000, 40000, 50000; on the 7160 25000 and 50000), `Present` = the cage's module present, `Optic` = nil (the module sits in the cage: reported on port 5), `IfName` = the SONiC interface name (`Ethernet5`), `Interfaces` = that one name, `Lanes` 1 |
| N+1..4 (a 2-lane mode) | empty slots | `Present` false, `Up` false, `Enabled` true, Media SFP28, `SpeedCaps` nil, `Reserved` true (the provision keeps their overrides for when the lanes come back, §16.15), nothing else. The Flex XG drew them "Not Connected" (the §6.6 capture); on 11.0.99 the Port Manager filters them as Disabled |
| 5 | the cable: the cage | `Up` while the lane switch is attached and the parent has the cage enabled, lanes with link or not (any lane up until 2026-11-18, §16.15), `Enabled` = the cage enabled on the parent, `Health.LinkChanges` = the cable's own drops, never a lane's, `SpeedMbps` = the cage's native speed (the highest speed in the parent cage's `SpeedCaps`: 100000 on the DX010), `FullDuplex` true, `Counters` = the lanes summed, `Health` summed, `Media` QSFP28, `Optic` = the cage's module, `Present` = the module present, `Neighbor` = the parent (§4), `MACs` none, `IfName` = the parent cage's `IfName`, `STPState` "forwarding", no VLAN config, no LAG |

`Snapshot.System`: `Vendor` "disunified", `Model` "Lane switch", `SKU` the
mode (`4x25G[10G]`), `Hostname` = the child's config name, `Serial` = the
MAC without colons (main's default), `Version` = the parent's `Version`
(the lanes run the parent's software), `MAC` (§4), `Addresses` = the
parent's dialled address first (§4), `Netmask`/`GatewayMAC`/`GatewayIP` =
the parent's, `Uptime` = the parent's, `CPU`/`Memory`/temperatures/fans/PSUs
= none (zero, `Has*` false: the profile shows nothing rather than the
parent's twice), `OOBInterfaces` none, `MACTable` = the lanes' entries,
`VLANs` = the parent's. `UplinkHint` 5. `Snapshot.UplinkPort()` finds port 5
by itself: its neighbour is a bridge that is not a `Child` and the port is
up while the lane switch is attached (§16.15).

Names (`devicemodel.Namer`, the driver's own): a lane is named by its SONiC
alias when the parent has one (`Eth2/1`), else its interface name; port 5
by the cage's alias (`Eth2`); the device `"<parent hostname> <cage alias>"`
(`core-1 Eth2`). `DefaultPortNames`/`DefaultDeviceNames` list the earlier
forms so a rename after a convention change still works while an operator's
own name is kept.

Capabilities (`devicemodel.Capable`), derived from the parent's claims:
`LACP`, `FEC`, `Jumbo`, `StormControl`, `BPDUGuard`, `STPAutoEdge`,
`STPPortCost`, `LoopProtection` as the parent claims them (they are per
port); `AggregateSessions` = the parent's; `MirrorSessions` 1 when the
parent has any (a lane onto a lane); `STP` false (switch-wide mode and
priority are the parent's), `IGMPSnooping`, `DHCPSnooping`, `SNMP`,
`LLDPMED`, `PortIsolation` false, `IPACLs`/`MACACLs` 0. The claims must be
true for what §5.1 applies.

When the cage is **not split** (one interface, `Lanes` 1), `Collect`
returns an error (`cage 2 of core-1 is not split`) and the loop treats the
child as a device that does not answer: informs are withheld once the
snapshot is stale (`informloop` `staleSilenced`), the controller shows it
disconnected, and it keeps its placement (a placement outlives the report,
§6.6). `Start` returns the same error; main's start retry (15 s doubling to
5 min) keeps trying, so a child declared before its cage is split, or whose
parent has not started yet (§5.3), comes up when it can. The cage's
`Lanes` changing between modes (4 to 2) changes the port layout: the loop
already logs a layout change; the controller keeps the five-port profile
and the lanes' overrides by index.

## 4. Identity, reachability, placement

- **MAC**: `options.mac` if set; else derived from the parent's system MAC:
  the first octet with the locally-administered bit set (`| 0x02`) and the
  multicast bit clear, the last octet replaced by the cage index. Stable
  across restarts, distinct per cage, never a real OUI's address. Logged
  at start. (The controller keeps the adopted key under this MAC in
  `state/<name>/device.json` as for any device.)
- **Address**: the child reports its parent's address. `System.Addresses`
  holds the parent's dialled address first (main takes `Addresses[0]` when
  there is nothing to dial), and the driver implements
  `devicemodel.AddressReporter` returning the parent's `CurrentAddress()`
  when the parent implements it, so an address move on the parent is
  followed. `Netmask` and `GatewayMAC` are the parent snapshot's. Proven
  fine in the capture (§6.6: the stub's `ip` and `connect_request_ip` were
  the parent's throughout; the parent's record was unchanged).
- **Placement**: the parent's inform reports the child's MAC in the cage's
  MAC table and as the cage's LLDP neighbour (§5.3), the way the
  `children:` knob does today (`internal/informloop/children.go`); either
  entry places, LLDP is the controller's preference, both are sent. The
  parent's cage reports **no neighbour of its own** while a child is
  attached (the hosts' neighbours belong to the lanes, §5.4), so the LLDP
  entry is never blocked by a host's.
- **Port 5's neighbour** is the parent: `ChassisID` = the parent's LLDP
  chassis id as the parent reports it for itself (`System.MAC` is the
  system MAC; the SONiC driver's chassis id is eth0's MAC, `internal/drivers/sonic/CLAUDE.md`
  -- use what the parent's own `lldp_table` would carry for itself, which
  the contract exposes, §6), `SystemName` = the parent's hostname, `PortID`
  = the cage's interface name, `IsBridge` true. The controller then also
  sees the edge from the child's side.

## 5. Control

### 5.1 The child's push goes to the lanes

The child implements `devicemodel.Controller` and `Planner`:

- `ApplyPorts(desired)`: desired ports 1..N are the lanes, in order; the
  call becomes `parent.ApplyLanes(ctx, cage, desired)` with the same
  `PortDesired` values and `Index` = the lane number. A desired entry for
  an empty slot (N+1..4) or for port 5 is dropped; a port-5 entry that
  carries anything but the profile's defaults (a VLAN set, a name, a
  disabled state) is logged once per change: the uplink's settings are not
  applied (a real switch's uplink is mostly untouchable in the UI; the
  capture showed the Flex XG's uplink drawer offers 100 GbE and FEC only).
- `PlanPorts(desired)` the same through `parent.PlanLanes`, so the loop's
  first-push hold and fresh-port withholding work unchanged: a child's
  adoption seeds the controller from the lanes as they are and holds a
  first push that would change one.
- The lane `PortDesired` carries the child's `MTU` (the lane switch's own
  jumbo setting). The driver implements `JumboSwitcher` when the parent
  does. The lanes take the child's MTU; the parent's cage plan no longer
  writes one (§5.4).
- `LAG` in a lane's desired is the child's UniFi aggregate id (the lowest
  member's index on the child). The parent maps it to a PortChannel id of
  its own range (§5.2).
- `MirrorSource` on a lane names another lane (the child's index); the
  parent maps it onto the lane interface. A mirror whose source is not a
  lane of this cage cannot be expressed and is refused with a note.
- `SpeedMbps` on a lane: a lane-speed change on that lane only, within
  the lane's `SpeedCaps`; anything else is refused with a note -- a lane
  never splits or joins the cage, and on a parent whose lanes share one
  speed (EOS, §7b) a lane speed is the cage's business on the parent. 0
  (auto) = what the lane runs.
- The child has **no** `DeviceController`, `AddressController`,
  `SSHKeyInstaller`, `SyslogController`, `Locator`, `Rebooter`,
  `PortCycler` (a `PortCycler` is cheap -- bounce the lane -- and may be
  added), `VLANController` (`EnsureVLANs`: the parent creates VLANs; the
  child's push names the same site VLANs, which `ApplyLanes` passes through
  the parent's `EnsureVLANs` first, §6). The loop logs what it cannot
  apply as it does for any device lacking the interface: STP mode and
  priority, IGMP, NTP, syslog, hostname, SSH keys, SNMP, time zone, IP
  Settings, DHCP guard and ACL rules of the child's push are the parent's
  business and are ignored; `set-locate` is reported only; Restart is
  refused with a log.

### 5.2 PortChannel ids

A lane aggregate is `PortChannel<100*cage + lag>` (`cage` the parent's
index, `lag` the child's UniFi id): cage 2's aggregate headed by its port 2
is `PortChannel202`. *(As built: `lag` is the number the push names, `lag=1`
for the first aggregate whatever its members, so the captured push makes
`PortChannel201`, §0.)* The parent's own aggregates are `PortChannel<lag>`
with `lag` a front-panel index, never ≥ 100, so the two never collide and
either side tells the other's by the id alone:

- the lane plan reads a lane in `PortChannel<n>` with `100*cage < n <
  100*cage+100` as `LAGID = n - 100*cage`; a lane in any other PortChannel
  (hand-made, or the parent's) reports `LAG` = its name, `LAGID` 0, and the
  lane plan leaves it alone with a note;
- the parent's cage plan never moves a lane in a PortChannel with id ≥ 100
  (`lagLeaves`), deletes one only when it is empty, the driver's own and in
  the range of a cage with no lane switch attached (§7c), and refuses to put a child cage into one of
  its own aggregates (a cage that is a lane switch cannot also be a member
  of the parent's LAG: note, not written).

The create is the existing one (`config portchannel add … --fast-rate true
--min-links 1`, the MTU hset, members out of their VLANs and in, the
PortChannel carrying the members' VLAN intent, the DUI ACL tables unbound
from the joining lanes and the PortChannel bound after -- all of it
`control.go`'s `lagJoins`/`lagLeaves`/`aclUnbind`/`applyACL`, unchanged
but for the id). LACP state per lane comes from `state_lag_member` as
today (`hardware.go`): `lag_member`, and on the aggregate's lowest lane
`aggregate_num_ports`, `lacp_state`, `partner_system_id` -- the ECS's
shape, now on the lane switch, which is exactly the LACP-partner picture
the whole exercise was for.

### 5.3 Attachment: how the child finds its parent and is reported by it

`devicemodel` gains a small in-process registry, vendor-neutral:

```go
// Attach records an opened device under its config name; Opened finds it.
func Attach(name string, d Device)      // main, after openAndStart succeeds; Detach on Close
func Opened(name string) (Device, bool)
```

main calls `Attach(o.name, sw)` once `openAndStart` returns, for every
device. The `breakout` driver's `Open` looks up `options.parent`; not
opened yet → an error main's start retry keeps retrying; opened but not a
`LaneProvider` → a permanent error (the retry still loops; the log says
why). It then calls `parent.AttachLaneSwitch(cage, Attachment{MAC, Name})`
(§6), which does three things on the parent: records the cage as a child
cage for its plan (§5.4), makes its folded cage report the child's MAC and
LLDP entry (the same effect as a `children:` entry, now produced by the
driver rather than by config -- the loop's `withChildren` keeps serving
config entries; the contract's attachment is reported by the parent
driver's own snapshot, so the two paths never disagree about what is a
child), and drops the cage's own neighbour. `Close` detaches.

Both parent and child run their own `informloop.Loop` with their own
inform session, state dir, reply log and provisioning, as any two devices
do today. The child's loop polls `Collect` at its interval and gets the
parent's **last** snapshot's lanes -- no device read; the parent's cycle
is the only SSH exec. A child's snapshot is therefore up to one parent
interval old, which is the same age the parent's own inform has.

### 5.4 The cage on the parent while a child is attached

*(As built: STP port settings and the switch-wide port features stay the
cage's, and a cage speed only ever picks the mode, §0's table.)*

The parent keeps one control on the cage: **its speed is the breakout
control** (`docs/drivers/sonic.md` §7.5: 25G/10G → `4x25G[10G]`, 50G →
`2x50G`, 100G/40G → join; the module rule of §10.9 too), and
**disabling the cage shuts every lane** (then the lanes' own `Enabled`
from the child is not applied until the cage is enabled again). Every
other setting of the cage's `PortDesired` -- VLANs, name, FEC, MTU, storm
control, STP port settings, mirror, LAG -- is **not applied** to a child
cage and is noted once per push version ("cage 2: a lane switch
(core-1-cage2) sets its lanes; the cage's own settings are not applied").
The parent's `PlanPorts` must count none of them either, or the parent's
first-push hold would wait on the child's lanes.

A join (100G on the cage, or the module rule) while lane aggregates or
lane mirror sessions exist: the plan removes them first in the same batch
(members out, mirror session removed, the ACL tables rebound without the
PortChannel, PortChannel deleted -- as built, the rebind before the delete:
sonic.md §11.25), then the breakout. Today a breakout is refused for a cage in an
aggregate or a mirror session (§7.5); for a child cage the child's own
aggregates are the parent's to dissolve, since the join is the operator's
decision on the parent. The child then stops answering (§3) and the
controller shows it disconnected until forgotten (`cmd/sitemgr
delete-device`; automated later, §12).

The parent's folded cage report changes for a child cage: `Neighbor` nil
(the lanes' hosts are on the lanes; the child's LLDP entry takes the
cage's neighbour slot), `SpeedMbps` = the cage's native speed (100000; a
split cage reports its lane speed today), the child's MAC in `MACs`
(beside the lanes' real FDB entries, which stay: a real upstream switch
sees every downstream MAC on the port). Counters, health, `Lanes`, the
module, `SpeedCaps` unchanged. Its media is the cage's own (QSFP28), not
its lanes': the join is a forced 100G or 40G on this port, and the
controller takes the FEC the drawer sends with it only from a QSFP28
(`docs/breakout-lag.md` §7, 2026-11-16).

## 6. The parent contract (`devicemodel`)

```go
// LaneProvider is a device whose broken-out cages can be presented as
// lane switches (the breakout driver). Lane indexes are 1..N in the
// cable's leg order (lane N = the leg printed N, §16.16); a
// PortDesired's Index is a lane index.
type LaneProvider interface {
	// Lanes returns the cage's lanes from the last snapshot, each a Port
	// of its own (Index = lane number, Interfaces = its one interface),
	// plus the cage itself as folded. ok is false when the cage does not
	// exist or is not split.
	Lanes(cage int) (lanes []Port, cage Port, ok bool)
	// LaneAlias is the device's faceplate label for a lane ("Eth2/1") and
	// for the cage ("Eth2"); "" when the device has none.
	LaneAlias(cage, lane int) string
	// ApplyLanes makes the cage's lanes match desired (a diff; idempotent;
	// the device's VLANs ensured first). PlanLanes reports which lanes
	// ApplyLanes would change, writing nothing.
	ApplyLanes(ctx context.Context, cage int, desired []PortDesired) (changed int, err error)
	PlanLanes(cage int, desired []PortDesired) []int
	// AttachLaneSwitch declares a child on the cage: the device reports
	// the child's MAC and an LLDP entry for it on the cage, drops the
	// cage's own neighbour, and stops applying the cage's port settings
	// other than speed and admin state (its lanes are the child's).
	// DetachLaneSwitch undoes it.
	AttachLaneSwitch(cage int, child Attachment) error
	DetachLaneSwitch(cage int)
	// LocalChassisID is what this device reports as its own LLDP chassis
	// id (what a neighbour of it sees).
	LocalChassisID() string
}

type Attachment struct {
	MAC  string // lower-case colon form
	Name string // the child's config name, reported as the LLDP system name
}
```

Nothing UniFi-specific crosses it: lane indexes, `Port`s and
`PortDesired`s. `Capable` on the parent gives the child its claims (§3).
`AddressReporter` on the parent gives the child its address (§4).

## 7. SONiC implementation notes (`internal/drivers/sonic`)

- **Per-lane ports beside the fold.** `buildPorts` already makes a full
  `Port` per interface (`lanePort(...)`) before folding it into the cage;
  keep them: `cagePort` gains `lanes []devicemodel.Port` (Index = 1..N in
  `ifNum` order, `Interfaces` = the one name, `Lanes` 1, the lane's own
  alias kept beside it) and the `Collector` stores them with `last`
  (`c.lanes map[int][]devicemodel.Port`, under `mu`). A lane's `LAG`/
  `LAGID`/`LACP` are read per interface as today (`lags[name]`,
  `state_lag_member`), with the id mapping of §5.2 applied for lanes of a
  child cage. `Lanes(cage)` copies from there.
- **The plan takes a scope.** `newPlan` keys `pl.ports` by UniFi index and
  walks `lanesOf(p)`; give it a scope: `{ports map[int]Port, pcBase int,
  laneOnly bool}`. The cage plan is `{snap.Ports, 0, false}` (today's
  behaviour); the lane plan for cage N is `{lanes of N keyed by lane
  index, 100*N, true}`. With `laneOnly`: `speed` writes `config interface
  speed <lane> <Mb/s>` only when the mode runs it (`SpeedCaps`), never
  `breakoutSpeed` or `moduleSpeed`; `pcName(lag)` is `pcName(pcBase+lag)`;
  `mirrorSource` resolves the source lane's interface within the scope;
  everything else (`portState`, `syncVLANs`, `lagLeaves`/`lagJoins`,
  `stormOps`, `stpOps`, `vlanMTUs`, `aclUnbind`/`applyACL`, the
  module FEC) runs unchanged on the lane as the single interface of its
  "port". `applyPorts` and `PlanPorts` take the scope; `ApplyLanes`/
  `PlanLanes` call them with the lane scope after `EnsureVLANs` for the
  VLANs the desired lanes name.
- **One apply at a time.** The parent's loop and each child's loop call
  into one `Collector`; `c.mu` guards `last`/`state` but not a whole
  apply. Add `applyMu` held across `newPlan` → batch → state commit, in
  `applyPorts`, `ApplyLanes`, `applyDevice`, `EnsureVLANs`, the address
  move and the SSH-keys script, so two plans never interleave their
  batches or diff against a state the other is changing. The write budget
  (`ApplyBudget`, 90 s) applies per call.
- **Child cages in the cage plan.** `c.children map[int]Attachment`
  (from `AttachLaneSwitch`). For a child cage `portState` writes only the
  admin state (every lane) and the speed (`breakoutSpeed`/`moduleSpeed`
  as today); `syncVLANs`, description, FEC, MTU (`vlanMTUs` leaves its
  lanes out), storm, STP, mirror and LAG are skipped with the §5.4 note;
  `lagLeaves`/`ownOrphan` ignore PortChannel ids ≥ 100; a cage plan that
  would join a child cage (a cage speed that changes the mode) first
  dissolves the child's PortChannels and mirror sessions in the batch
  (`-f` removes VLAN memberships, not aggregates: do it explicitly) and
  the `breakoutBlocked` refusal for "a cage in an aggregate" does not
  apply to the child's own. `PlanPorts` (controller-only) must leave the
  same things out.
- **The folded cage with a child**: `Neighbor` nil, `MACs` + the child's
  entry (VLAN = the native stand-in's UniFi id 1, `PortIndex` = the cage,
  `LastSeen` = the collect time, the learn time the loop's tracker's),
  `SpeedMbps` = `max(SpeedCaps)`.
  `LocalChassisID()` = eth0's MAC as `LLDP_LOC_CHASSIS` carries it
  (`collect.py` already prints it; `MgmtMAC`).
- **l2d (RSTP)**: the lane plan's `stpOps` write per interface as today;
  l2d's config is per port and the lanes are ports to it. Nothing new.
- **Hardware**: FEC codeword counters, link changes and the FDB are per
  interface already (`hardware.go`, `lanePort`); the module (`xcvr` keyed
  by the first interface) goes to port 5.
- `collect.py` needs no change: every table it prints is per interface.
- **The VLANs' MTU (2026-11-15).** The lane plan ran no `vlanMTUs`, and
  the cage plan's list was the device's own. So a VLAN only the child
  listed kept its `Vlan<id>` netdev at vlanmgrd's 9100 (sonic.md §12), and
  neither half followed a jumbo flip. Now each VLAN takes the lowest MTU of
  the pushes that list it: the device's, and each attached child's
  (`Collector.mtuWant`: each plan's last applied port MTU). Both plans
  compute the same value. The lane plan writes only the VLANs the device's
  push does not list, never the native stand-in. A new lane VLAN is made at
  the child's MTU. Tests: `TestLaneOnlyVLANMTU` and
  `TestReplayLaneSwitchVLANMTU`, over the 4x25G capture with vlanmgrd's
  netdev modelled (`FixtureRunner.VLANNetdevs`). The full write-up is
  sonic.md §11.29.4.

## 7b. Arista implementation notes (`internal/drivers/arista-eos`)

**As built (2026-11-15).** `lanes.go` and the scoped `plan()` in
`apply.go`; tests on captures of the 7160's empty QSFP test cage split on
4.26.14M (`docs/fixtures/arista-eos-4.26.14M/split-cage54*/`, below) and
on the cage 50 split of the 2026-09-19 capture. Where it departs from the
spec of 2026-11-02 (kept below, marked):

- **Channel groups and sessions: `1000 + 10*cage + lag`**, not
  `100*cage+lag`. EOS 4.26.14M takes `channel-group <1-2000>` (live
  2026-11-15 in an aborted session: 2000 accepted, 2001 and 5402 "Invalid
  input"), so the spec's numbers for the Arista's QSFP cages 49-54
  (4901..5499) cannot be written. Cage C's lane groups are 1001+10C..
  1009+10C (cage 54: 1541..1549), cage 1..99 (`AttachLaneSwitch` refuses
  the rest), a lane switch's aggregate ids 1..9 (more is refused with a
  note). A lane mirror is `monitor session <1000+10*cage+lane>` (the
  destination lane; EOS names sessions, "1542" was accepted). The
  device's own groups and sessions are numbered by a port index, under
  1000, so either side tells the other's by the number: the fold never
  reports a group of 1000 or more as its own aggregate (`LAGID` 0, the name
  kept) and reads only sessions under 1000 as its own mirrors; the lanes
  only sessions of 1000..1999.
- **Lanes beside the fold, by running the same readings twice.** Every
  per-interface parser takes an interface key (`ifKey`): the fold's is
  `parseEthName` (a port per slot), the lanes' gives each lane of a split
  cage a port of its own (`buildLanes`), renumbered 1..N in EOS lane order.
  So a lane has everything the fold reads per interface -- state, speed,
  counters, link drops and held STP changes, LLDP neighbour, LACP and its
  channel group, VLANs, storm control and its drops, errdisable, FEC and
  its codeword counters (the same `phy detail` replies, no extra command),
  STP state and role, MACs, the guard's rogue-DHCP drops -- and nothing
  is parsed twice in two ways. `Optic` nil (the module is the cage's).
  `SpeedCaps` is the one speed the cage's lanes run (`AdminSpeed`, 25000
  on the captures); media SFP28 below 50G, QSFP28 at 50G.
- **The owned cage keeps its STP port settings**, as on sonic: BPDU guard
  and the edge (`portfast` + `bpdufilter`) stay the cage's on every lane.
  The spec had the cage plan skip them; but the lane switch claims none of
  them (breakout §0), so the controller pushes it none, and skipping them on
  the cage would leave nobody setting them. The lane plan writes neither.
  The cage plan keeps the admin state (every lane) and the speed (split,
  lane speed, join); description, VLANs, FEC, storm control, the device's
  own LAG and mirror are skipped with a note (logged once), and
  `PlanPorts` counts none of them. A disabled cage holds every lane down
  (`LaneView.CageDisabled`; the lane plan never brings one up).
- **The module rule** (since 2026-11-17, `layout.go`,
  [`arista-eos.md`](arista-eos.md) §14, the table of
  [`module-layout.md`](../module-layout.md)): on Auto an owned cage keeps
  any port count its module runs, so a lane switch's lanes are never
  re-speeded by it; a join it asks for takes the path below. The parent
  implements `devicemodel.LayoutPlanner` (`PlanLayout`) as sonic does.
- **The join** (a cage speed of 40G or more on an owned split cage, the
  controller's or the module rule's) puts
  `no monitor session` for each lane session the lanes report and `no
  channel-group` on each lane in a lane group ahead of the speed, in the
  same batch, and the cage's lanes are dropped from the view until the next
  collect. The emptied Port-Channels go in the same batch, after their
  members (`no interface Port-Channel<n>`: EOS keeps an emptied one;
  since 2026-11-15, df0f3bd).
- **The lane plan** is `plan()` with `planScope{cage}` over the cage's
  lanes: state, name, VLANs (a lane in an aggregate takes them from the
  Port-Channel's, `Port-Channel<laneBase+lag>`, as the device's own),
  `channel-group <laneBase+lag> mode active` / `no channel-group`, FEC,
  storm control, a lane-to-lane mirror; no speed: a lane speed other than
  the one the lanes run is refused with a note naming the device's port.
  A lane in a channel group the scope does not own (another cage's range,
  the device's own, one by hand) is left in it, aggregate and VLANs, with
  a note; so is a cage in a lane group with no child attached (a lane
  switch's group outlives its config entry while it has members; an empty
  one goes, §7c). After a batch the lanes and
  the Port-Channels written are marked, so a second apply before the next
  collect writes nothing.
- **One write at a time**: `lockApply` (a one-slot semaphore that gives up
  with the caller's context) around `Collect`, `ApplyPorts`, `ApplyLanes`,
  `EnsureVLANs`, `ApplyDevice`, `ApplyAddress`, `InstallSSHKeys`,
  `CyclePort` and `ApplyFanMode`.
- `LocalChassisID()` is `show lldp local-info`'s `chassisId`, now a start-up
  command; `LaneAlias` is `""` (EOS has no faceplate alias). The `Mode` is
  "<lanes>x<lane speed>G" ("4x25G").
- The child's cable port (`breakout/snapshot.go`) now adds the lanes'
  drops rather than their link transitions (each up lane's rise counted
  once more for every lane, the same error as the Arista's own fold had,
  `docs/drivers/arista-eos.md` §4).

**Captures** (2026-11-15, the empty test cage of `local-information/site.md`,
each split in a `commit timer` session that held the deployed bridge off
and was aborted after; the switch left as found): `split-cage54/` (every
start-up and poll command with the cage at 4x25G), `split-cage54-lag/`
(lanes 3-4 in `Port-Channel1541`, session 1542 mirroring lane 1 onto lane
2), `split-cage54-flexxg/` (the batch the Flex XG aggregate push produces,
run on the switch: lanes 2-4 in 1541 with RS, the Port-Channel Allow All),
`split-cage54-diverged/` (the first try, whose `interface Ethernet54/1-4`
range stopped after lane 1 at the "transceiver not present" warning:
lanes 2-4 at 10G, errdisabled). The join's commands were checked in a
session on top of a split with a lane aggregate and a lane mirror (`no
monitor session 1543`, `no channel-group`, `speed forced 100gfull`:
accepted, aborted). **What the test cage could not show:** it has no
module and no link, so no lane came up, no LACP partner, LLDP neighbour or
MAC was seen on a lane, no FEC was negotiated, and no traffic crossed a
lane mirror; whether the 7160 runs a lane mirror session beside the
device's own (it claims one) is not known.

*The spec of 2026-11-02, as written:*

The 7160's capture (`docs/fixtures/arista-eos-4.26.14M/`) has cage 50 split
to 4x25G (`Ethernet50/1..4`), so every lane test runs on real data.

- **Per-lane ports beside the fold.** `portsFromInterfaces` builds a
  `lanePort` per `Ethernet<slot>/<lane>` and folds it into its `slotAcc`;
  keep the lanes (`Index` = the lane number from `parseEthName`,
  `Interfaces` = the one name) on the folded port's side and in the
  `Collector` with `last`. Everything the second wave attaches is per
  interface already and must land on the lanes as well as on the fold:
  LLDP neighbours, LACP, FEC and PCS counters, counters, the MAC table,
  errdisable, STP state. For a child cage the fold carries no neighbour
  and no LAG/LACP of its own (§5.4).
- **Lane speeds are a cage property on EOS**: a lane-speed change must
  reach every lane or the others errdisable "speed-misconfigured". So
  `Lanes()` reports each lane's `SpeedCaps` as the one speed the lanes
  run, `ApplyLanes` refuses any other speed with a note, and the parent's
  cage speed stays the only speed control.
- **The lane plan**: the same per-port routines on the lane; no
  `speedCommands`. LAG: `channel-group <100*slot+lag> mode active` *(as
  built: `1000+10*slot+lag`, above)*; the Port-Channel gets the members'
  VLAN intent; mirror `monitor session <100*slot+lane>` *(as built:
  `1000+10*slot+lane`)*. `write memory` ends the batch; `EnsureVLANs`
  first.
- **Reading a lane's LAG**: the §5.2 rule on the lane's channel group; any
  other group is reported by name with `LAGID` 0 and left alone with a
  note. The cage plan never touches a lane switch's group, refuses
  `lagCommands` on a child cage, refuses a mirror whose source or
  destination is a child cage, and before a join removes the lane groups
  and sessions in the same batch.
- **Child cages in the cage plan**: shutdown and speed only; VLANs,
  description, FEC, storm, BPDU guard, STP edge, LAG and mirror skipped
  *(as built: BPDU guard and STP edge kept, above)*.
- `LocalChassisID()` from `show lldp local-info`; `LaneAlias` `""`;
  `applyMu` across every write, as for SONiC.
- **No VLAN MTU (checked 2026-11-15).** An EOS VLAN has no MTU of its own,
  and the driver writes none at all (jumbo is logged, not applied:
  `arista-eos.md` §6). It makes no SVI either: its one address write is
  the management address move, on the interface it is reached on. So a VLAN only the child lists
  needs nothing here. The sonic parent's gap (§7) has no counterpart on
  EOS.

## 7c. A detached lane switch's aggregates (both parents, 2026-11-15)

A lane switch is *detached* when its config entry is removed and the bridge
restarts: `main` attaches only the entries it reads (`AttachLaneSwitch`
before the parent's loop starts), and nothing else detaches one. What it
leaves on the cage's lane range (`Port-Channel<1000+10*cage+1..9>` on EOS,
`PortChannel<100*cage+1..99>` on sonic) was nobody's: the parent's plan
owned only its own range, and the lane plan runs only while a lane switch is
attached. An aggregate with members stayed, noted, which is right; an empty
one stayed for good, which was not (the case: the lane switch's members
taken out by hand, a lane batch that failed half-way, SONiC's forced
breakout dropping a member silently, or EOS keeping the interface when its
last member leaves).

**The rule.** The contract stands: a parent never touches a PortChannel
outside its own range while a child is attached, and an attached cage's
lanes are the child's. For a cage with **no lane switch attached** (split or
joined), the parent's own plan takes the cage's lane range for one thing,
removal:

- **empty and the driver's own** -- removed, as an orphan of the plan's own
  range is: on EOS a Port-Channel carrying only the driver's lines (its
  VLANs, its own ACL: `driverChannelLine`); on sonic one with the LACP
  settings only the driver's `config portchannel add` writes (`ownOrphan`),
  its VLANs stripped and ACL tables unbound first, as `lagJoins` does for
  its own. It changes no port, so the first-push hold does not wait on it;
- **with members** -- left as it is, with a note naming them ("... no lane
  switch is attached to port N: left as it is while it has members ...").
  It still bundles lanes, maybe toward an LACP partner; the controller's
  push for the cage says nothing about lane aggregates, so the parent has
  no intent to replace it with; and a lane switch attached again takes it
  back as it was. The operator takes the members out (or re-attaches and
  removes the aggregate from the UI), and the next plan removes it;
- **with a line the driver never writes** (EOS: a description, an MTU,
  another ACL; sonic: SONiC's default LACP settings) -- left as made by
  hand, noted, as anywhere.

Why the parent: an empty PortChannel has no traffic and no intent behind
it, and it is in a range only the driver's lane switches write, so
removing it loses nothing, and no other plan ever would. While a lane switch is attached the
range stays the child's even with the cage joined (a join made by the
parent's plan dissolves the child's aggregates itself).

Membership is read from every lane, not the fold: the fold carries one
channel group per cage, and a split cage's lanes can be in two
(`detachedLaneChannels`, `internal/drivers/arista-eos/portchannel.go`;
sonic reads `PORTCHANNEL_MEMBER`, `pl.sim.lags`, `detachedLane` in
`control.go`).

**Tests.** Arista, on captures of the empty test cage (2026-11-15, one
sanitizer run; `docs/fixtures/arista-eos-4.26.14M/lane-po-*`): the cage split
to 4x25G with lanes 3-4 put in `Port-Channel1541` and taken out again
(`lane-po-empty/`: the Port-Channel left with the lanes' inherited
`switchport mode trunk`; its `show-running-config-handmade.json` the same
with a description), after `no interface Port-Channel1541`
(`lane-po-removed/`), and the cage joined back with an empty
`Port-Channel1541` (`lane-po-joined/`). Each state was made with plain
`configure` under a hold session, aborted after; the switch was left as
found (running and startup unchanged, the deployed bridge wrote nothing in
the window). `lanes_detached_test.go`: the removal from a split and from a
joined cage, once, read back as the capture after it; an attached lane
switch keeps its range (its own lane plan removes the Port-Channel); a
hand-made one and one with members stay, noted. Sonic, on the DX010's split
capture: a lane switch makes `PortChannel201`, is detached, the members
are taken out by hand (`config portchannel member del`, the fixture
runner's model of it), and the device's plan removes it once
(`lanes_test.go`).

## 8. Loop, main, config, presentation

- `cmd/disunified/main.go`: open a driver when `driver` is set even with
  no `url`/`ssh` (the breakout driver, and `stub` with a file, both have
  nothing to dial); `devicemodel.RegisterOpened` after
  `openAndStart`, `UnregisterOpened` on exit; `o.ip` from `Addresses[0]` already
  covers the child; `-list-drivers` shows it. Nothing here is
  deployment-specific: the container and the on-switch package run the
  same `runConfig` over their own `config.yaml`, and a child is an entry
  in the file that holds its parent (§1). `-collect-once` with a config
  file opens devices one after another, so a child there reports "parent
  not opened" -- document it; it is a probe, not the service.
- `internal/config`: §2's rules (`parent`, `cage`, the `USFXG` default,
  no transport needed, one child per cage), tested.
- `internal/informloop`: no change for the attachment (the parent driver
  reports it); `withChildren` stays for config entries. A `Collect` error
  on a child is the existing "device does not answer" path. The loop's
  "device settings not supported" notes cover the missing interfaces.
- `internal/device` (wire): nothing new -- the stub's inform under the
  same tables was adopted, placed and configured in the capture; port 5's
  `is_uplink` comes from the descriptor's uplink port as today
  (`UplinkPort()` = 5).
- `internal/unifiapi`: seeding the child's lane overrides at adoption
  works as for any device. The capture's quirk (a forced-speed override
  wins over the inform in the stored record): the seed writes a lane's
  speed override only when the lane runs a forced speed (`AdminSpeed`),
  which `SeedPortOverrides` should already express -- check it, test it.
- Docs: this file becomes the driver's write-up as it is built (§6.6 of
  `breakout-lag.md` for the capture, `docs/feature-map.md` and
  `docs/support-matrix.md` rows for the lane switch, `docs/adding-a-device.md`
  one line, `internal/drivers/CLAUDE.md` one bullet: a parent exposes
  `LaneProvider`; a child driver has no device), a `CLAUDE.md` in the
  driver directory with the facts that cost time.

## 9. What a push to the child does not do (and says so once)

Switch-wide keys of the child's `system_cfg` (STP mode/priority, IGMP,
NTP, syslog, hostname, SSH keys, SNMP, time zone, IP Settings, DHCP guard,
ACL rules): nothing to apply to, the parent applies the site's; logged
once per setting per push version. `set-locate`: reported only. Restart:
refused with a log (the parent is what restarts). Firmware upgrade:
emulated as on every device. Port 5's own settings: §5.1.

## 10. Tests (before any live run)

Fixtures, real captures only:

- The DX010's capture with a split cage: the breakout tests already build
  a split cage in the `FixtureRunner`'s CONFIG_DB from
  `dx010-platform.json` (`fixture_breakout.go`); the lane tests start
  from a split cage 2 that way, and from the real
  `collect-20261101.txt`/`collect-acl.txt` with cage 2 split in the
  fixture (the 2026-11-01 split was done live from the UI; its capture is
  the §11.6 run -- if a `collect` with a split cage exists in the
  `sonic-*` fixture dirs, use it, else take one on the next live run and
  add it, §11).
- The controller's push for a lane aggregate:
  `docs/fixtures/controller-10.6.109/system_cfg-flexxg-aggregate.txt`
  (the stub's ports 2-4 aggregated, captured 2026-11-02) and the undo.
- The controller's records from the capture:
  `rest-device-flexxg-placement.json`.

Tests:

- `internal/drivers/breakout`: the snapshot from a split cage (4 lanes
  and 2 lanes: ports, empty slots, port 5, System, names, capabilities,
  the derived MAC, the address following the parent); the not-split
  error; `ApplyPorts` mapping (lanes, dropped port 5 with its note,
  refused speeds and mirrors); a fake `LaneProvider` for the driver's own
  tests.
- `internal/drivers/arista-eos`: `Lanes(50)` from the real capture (four
  lanes with their own neighbours, LACP, FEC counters, MACs); the lane
  scope on the fixture transport -- state, name, VLANs, FEC, storm, BPDU
  guard, STP edge, the refused lane speed, a lane-to-lane mirror, the
  aggregate of lanes 2-4 (`channel-group 5002 mode active` on each, the
  `Port-Channel5002` VLAN intent, `write memory`; *as built 1541 on cage
  54, §7b*), its dissolution,
  idempotence; the cage plan with a child attached (shutdown and speed
  only, the note, channel groups ≥ 100 untouched, the join issuing `no
  channel-group` first, `PlanPorts` counting none of the skipped
  settings); the folded cage's report; `LocalChassisID` from the
  local-info fixture.
- `internal/drivers/sonic`: `Lanes(cage)`; the lane scope end to end
  against the fixture CONFIG_DB -- state, name, VLANs (native mapping),
  a lane speed and a refused one, FEC, storm, STP, a lane-to-lane mirror,
  the aggregate of lanes 2-4 (`PortChannel202`, fast rate, min-links,
  MTU hset, VLAN move, ACL unbind/bind) and its dissolution, idempotence
  (a second apply writes nothing); the cage plan with a child attached
  (admin state and speed only, the note, PortChannel ≥ 100 untouched, the
  join dissolving the lane aggregate first, `PlanPorts` counting none of
  the skipped settings); the folded cage's report (no neighbour, the
  child's MAC, native speed); `applyMu` (two applies serialised).
- `internal/informloop`: a replay of the recorded Flex XG aggregate push
  through a child loop onto a parent `sonic` collector with the fixture
  runner, and the same push onto a parent `arista-eos` collector on the
  fixture transport (cage 50) -- the expected batch on the parent, the reply log, a zero-change
  second cycle; the first-push hold on a child whose lanes differ from the
  controller's defaults; the child going stale when the cage joins.
- `internal/device`: the child's inform against the contract test's
  checks (the stub's was accepted by the controller; the tables are the
  same code).
- `internal/config`: §2.
- `go vet ./... && go test ./...` and `scripts/check-site-info.sh --staged`
  before every commit; nothing site-specific anywhere (`local-information/`
  holds the real names, cage and addresses).

## 11. Live verification order (the DX010, from the controller)

Prerequisite: a free cage with a 4x25G breakout DAC whose far side is a
host with two or three of the lanes in one LACP bond (Clint cables it; the
cage and host are named in `local-information/site.md`). Never the uplink
cage. The bridge runs on the switch (`sonic-on-switch.md`): the child is
one more entry in `/host/disunified/config.yaml`, the package rebuilt and
installed as that document says.

1. Deploy with the child declared; the cage still whole: the child logs
   "not split" and retries; the parent unchanged. Record the parent's
   zero-change reconcile.
2. Split the cage from the parent's port drawer (25G). The parent's log
   shows the breakout; the child starts, goes pending; adopt it by exact
   MAC (`cmd/devmgr adopt`), never Adopt All (a declared child is adopted
   by hand; an automatic one adopts itself, §16.12). Placed under the cage within
   a minute; the parent's record gains the downlink entries. The
   first-push hold seeds the lanes. Record both devices' records and the
   child's first inform (scrubbed).
3. The UI walk on the child: lanes with their hosts' neighbours, counters
   moving, FEC, the uplink's module on port 5.
4. Mark the bonded lanes Aggregate on the child. The parent's log shows
   `PortChannel2<nn>` created, the lanes joined; `teamdctl` on the switch
   shows the partner; the child's inform carries `lacp_state` and
   `partner_system_id`; the UI shows the aggregate with its members. The
   next cycle writes nothing. Traffic from the host spreads over the
   lanes (the host's bond is up).
5. Remove the aggregate in the UI; the PortChannel dissolved, lanes back
   in their VLANs; zero-change cycle.
6. A lane setting each: name, a tagged VLAN, disable/enable, storm
   control, a forced 10G and back, a lane-to-lane mirror if a host can
   see it. Each restored.
7. Jumbo on the child vs the parent: both ways, the lanes' MTU follows the
   child.
8. Join the cage from the parent (100G) while an aggregate exists: the
   parent dissolves the aggregate, joins; the child goes stale, the
   controller shows it disconnected; forget it (`cmd/sitemgr
   delete-device`). Split again: it comes back pending (new adoption; the
   same MAC, so the old record must be forgotten first -- note in the doc).
9. Restart of the switch with a child adopted: both come back, the child
   after the parent; the placement kept.

Record: the logs, both records at each step, the pushes into fixtures
(scrubbed), §6.6-style answers into this document's "live" section, the
feature map and support matrix rows.

## 11b. Live verification on the 7160

The same steps as §11 on the Arista's down QSFP test cage
(`local-information/site.md`) with a breakout DAC to a bonded host, the
child declared in the container's `config.yaml` and the container
redeployed (ships `HEAD`; bounces every bridged device for about a minute).
Differences to record: the lane speed refused on the child and set on the
parent instead; `show port-channel summary` and `show lacp neighbor` for
`Port-Channel<1000+10*slot+lag>` (§7b as built; cage 54's first is 1541);
the join issuing `no monitor session` and `no channel-group` first. The
7160 has been plugged in again since 2026-11-12, and the lane batches have
been run on its empty test cage by hand (§7b); what waits is the child
entry, its adoption (Clint's) and a far end. The entry, in the container's
`config.yaml`:

```yaml
  - name: leaf-1-cage54
    driver: breakout
    options:
      parent: leaf-1       # the switch's own entry
      cage: "54"
```

## 12. Later

- **Automatic lane switches**: built 2026-11-16 (§16). A joined cage's
  is retired since 2026-11-18 (stopped, forgotten in the controller, its
  state removed: §16.13).
- A `PortCycler` on the child (bounce one lane).
- `docs/breakout-lag.md` §4-5 (shape 1) stay as the record of the road
  not taken; nothing there is built.

## 13. Open questions for the build (decide, note the answer here)

*(Answered 2026-11-14 as below: native speed, accept and wait, honoured.)*

1. The parent's cage `SpeedMbps` while a child is attached: the native
   speed (this spec) shows the cage as a 100G link to a switch, which is
   the cable's capacity and what the capture drew well; the alternative
   (the lane speed, as today) would read as a 25G link. Native.
2. Whether `AttachLaneSwitch` should also require the cage to be split
   (refuse otherwise) or accept it whole and wait: accept and wait (§3),
   so a child can be declared before the split.
3. Whether a child cage's `Enabled` on the parent should be honoured at
   all, or the cage's state left to the lanes: honoured (a cage disabled
   on the parent is every lane down), because "disable the port" on the
   parent must mean something.

## 14. Still open after the build (2026-11-14)

1. **The stored speed follows a forced override** (§6.6.3 of the note:
   50000 sent, 25000 stored on lanes the aggregate push had forced to 25G).
   Not fixed in code: the cause is the controller's own record, and the
   seed (`unifiapi.Client.Provision`) writes VLANs and the admin state only.
   Seeding a lane's speed would *create* the forced override the quirk
   comes from, and the override's speed keys have never been captured (no
   `port_overrides` record with a speed in `docs/fixtures`). The lane
   switch reports what each lane runs, takes auto as "what it runs", and
   refuses a forced speed the lane does not run with a note naming it; so
   after a re-split (4x25G to 2x50G) with the aggregate's forced 25G still
   in the overrides, the push asks 25G of a 50G lane, nothing is written,
   the note says why, and the record keeps showing 25G until the operator
   sets the lane to auto. What a fix needs: a capture of the child's
   `rest/device` `port_overrides` after the aggregate (the speed keys), then
   a rule (clear a lane's forced speed when the mode changes under it).
2. **The record disconnected about 90 s after the aggregate push** (seen
   once with the stub). The reply log of that run (kept site-side) shows
   the stub informing every 30 s and every inform answered HTTP 200 through
   the window, while the controller's record says `disconnection_reason:
   MISSED_INFORM, last_seen '<the push's inform>', considered_lost
   '<last_seen + 30 s>'` and reconnected at the next push -- a controller-side
   state after the push, not the bridge's cadence. Not chased further; the
   live run's step 4 watches for it (§15).
3. **A parent that is a real driver**: built and tested for `sonic` against
   the DX010's capture and for `arista-eos` against the 7160's (§7b, the
   lane batches also run on its empty test cage by hand), neither adopted
   live. A parent on an up cage with its own neighbour: on an owned cage the
   child's LLDP entry replaces the hosts' (they are the lanes', on the
   child), by design; `children:` keeps its old rule (a port's own
   neighbour wins) for the experiment knob. On the Arista: no lane has had
   a link (the test cage is empty), and whether the 7160 runs a lane mirror
   beside the device's own session is not known.
4. **STP on a lane aggregate -- closed 2026-11-15** (sonic.md §11.25.1).
   `l2SetPorts` named the PortChannel of a cage's *first* interface only,
   so a lane aggregate that leaves lane 1 out (the captured 2-4) ran at
   mstpd's defaults. It now names every bridge port a cage's interfaces
   make -- each interface, or its PortChannel -- with the cage's settings,
   and `ApplyLanes` re-derives them after a lane batch. **Whose intent:
   the parent's cage**, because the lane switch claims no STP (§0), so its
   push carries none and the UI offers none on it; the cage's BPDU guard or
   loop protection covers every lane, aggregated or not. Verified live on
   the DX010's cage 29 (a probe built from the branch; mstpd and l2d's
   STATE_DB showed `PortChannel2901` with admin edge and BPDU guard, l2d's
   loop guard listed it) and by `TestLaneAggregateTakesTheCageSTP`. Moving
   the settings to the child is still item 6.
5. **`config portchannel del` of a PortChannel an ACL table binds -- closed
   2026-11-15** (sonic.md §11.25.2). Live: the delete succeeds but leaves
   the table naming the PortChannel, orchagent keeps the LAG (`Failed to
   remove ref count 1 LAG`), and **the join's breakout is refused** by
   sonic-yang (`Invalid value "PortChannel2901" in "ports" element`): the
   join as built would have failed every cycle. Fixed: the plan rebinds the
   driver's tables without the PortChannel before deleting it (in
   `dissolveLanes` and in `lagJoins`' emptied-PortChannel path), verified
   live in that order on the same cage. The FixtureRunner models the
   delete and the refusal from the capture
   (`portchannel-del-acl-20261115.txt`); `TestLaneJoinUnbindsTheACLTables`.
   Still unrun: the join through a deployed bridge with a lane switch
   attached (the hand run replayed its command sequence), part of §15.
6. The lane switch claims no STP, isolation, port security, egress limit
   or LLDP-MED (§0's table); moving them to the child needs the switch-wide
   computations to take both loops' intent.
7. Automatic lane switches (§12, built 2026-11-16) and the bridge
   forgetting a retired child (built 2026-11-18, §16.13).
8. **A lane at 50G with a far end** (§16.15): the re-split, its batches and
   the controller's side are live on an empty cage; no lane has linked at
   50G, and the module rule's FEC on a 2x50G half has not met a far end.
   Rack day.
9. **The Arista's re-split is fixture-tested only** (§16.15): `50gfull` and
   `25gfull` on /1 and /3 are the captured commands, but no lane switch has
   sent them, and a 2x50G cage brought back to 4x25G takes the hidden /2
   and /4's own speed lines from before the 2x50G, unread.
10. **Two lanes asking for two modes change nothing** (§16.15): a 25G save
   on lane 2 beside lane 1's forced 50G is accepted by the controller and
   written by no one, with a note; the way back is the lane that holds the
   50G (or Auto on it first).

## 15. The first live adoption (DX010, cage 2)

**Superseded in part, 2026-11-16.** This section was written for an empty
cage 2 and a declared lane switch. Since then cage 2 is in use (a 100G DAC,
up), the breakout cable went into cage 3 (split to `4x25G[10G]`, lanes
`fc`, nothing on the far ends), and the controller turned out to refuse the
drawer's 25G save on a whole cage (`docs/breakout-lag.md` §7), so step 2
below cannot be done from the drawer. The first adoption runs on cage 3
through §16.8; steps 3 to 8 here still describe what to look at, with cage
3's numbers (Ethernet8-11, `PortChannel301`).

Clint's to start; nothing here has been run. The DX010's bridge runs on the
switch (`docs/drivers/sonic-on-switch.md`), so the lane switch is one more
entry in `/host/disunified/config.yaml`, beside the switch's own, and the
package is rebuilt from a commit that has this change.

1. **Build and install** the package from the commit (`docs/install.md` §7;
   the update steps are in `local-information/site.md`). Before the
   restart, add to `/host/disunified/config.yaml` (keep a backup):

   ```yaml
     - name: dx010-cage2
       driver: breakout
       options:
         parent: dx010        # the switch's own entry
         cage: "2"
   ```

   Expect in the journal: `lane switch dx010-cage2 attached to port 2 as
   <MAC>`, then for the child `start attempt N failed ... cage 2 of ... is
   not split` every retry while the cage is whole. The DX010's own next
   reconcile writes nothing (`sonic apply` absent).
2. **Split cage 2 from the DX010's port drawer** (25G). The parent's log
   shows the breakout; within one retry the child logs `breakout: dx010
   cage 2 (4x25G[10G]) as <MAC>` and informs as `USFXG`, PENDING. Adopt it
   by exact MAC (`cmd/devmgr adopt`, never Adopt All; this was a declared
   child, which is still adopted by hand, §16.12). Expect CONNECTED
   within ~10 s and placement under the DX010's port 2 within a minute
   (`uplink_mac` the DX010, `uplink_remote_port` 2); the DX010's record
   gains the child in `downlink_lldp_macs`/`downlink_table`. With an
   `api_url` the switch can reach, the child seeds the controller from the
   lanes and its first push applies with nothing changed; without one the
   first push is held (`HOLDING the first push after adoption ... ports
   [1 2 3 4]`: the controller's default for an unseeded port is Allow All,
   the lanes are native only) until the lanes are set in the UI. Save both records (scrubbed) and the
   child's first inform.
3. **UI walk on the child**: four SFP28 lanes at 25 GbE (no link on the
   empty cage), port 5 QSFP28 100 GbE marked uplink, the module (if any) on
   port 5, names `Eth2/1`-`Eth2/4`.
4. **A lane setting**: rename lane 1, then back: `hset 'PORT|Ethernet4'
   description` in the parent's journal (`sonic apply (cage 2 lanes, ...)`),
   then a zero-change cycle. Watch the child's record across the push for
   the disconnect of §14.2.
5. **A VLAN only the child carries, and its MTU** (sonic.md §11.29.4,
   never run live). On the child, tag lane 1 with a network no DX010 port
   carries.
   - Expect in the parent's journal `sonic: creating VLANs [<id>]` with
     `hset 'VLAN|Vlan<id>' mtu 1500`.
   - Within one cycle of either loop, expect `ip link set dev Vlan<id> mtu
     1500`, then a zero-change cycle.
   - Read both halves on the switch: `sonic-db-cli CONFIG_DB hget
     'VLAN|Vlan<id>' mtu` and `ip -j link show Vlan<id>`.
   - Turn Jumbo Frames on for the child alone, if the controller offers it
     per device. Expect one lane batch with the lanes at 9216, `VLAN|Vlan<id>`
     at 9216 and its netdev at 9100. `Vlan4094` stays at the DX010's MTU.
     If jumbo is the site's only, both pushes flip, and `Vlan4094` moves at
     the DX010's next plan.
   - Turn jumbo back off. Both halves go to 1500.
   - Untag the network. The DX010's next plan deletes `Vlan<id>` (§11.29).
   - Record the journal lines and both reads.
6. **The aggregate**: on the child, mark lanes 2-4 Aggregate. Expect
   `PortChannel201` created on Ethernet5-7 in one batch (the FEC note for
   `cl-91`), the next cycle writing nothing, the child's ports 2-4 reporting
   it. Without a cabled far side the members stay down; with a breakout DAC
   to a bonded host (the real test) `teamdctl PortChannel201 state` shows
   the partner and the child's inform `lacp_state`. Remove the aggregate in
   the UI: the PortChannel goes, the lanes back in their VLANs, zero-change
   cycle.
7. **The join**: set the DX010's port 2 to 100G (or auto with a 100G
   module) with an aggregate present: one batch dissolves `PortChannel201`
   then breaks out to `1x100G[40G]` (check the ACL tables stay `Active`,
   §14.5). The child stops answering (`not split`), the controller shows it
   disconnected.
8. **Undo**: forget the child (`cmd/sitemgr delete-device`, exact MAC),
   remove its entry from `/host/disunified/config.yaml`, restart the
   service; set port 2 back to what it was. A forgotten lane switch that is
   split again comes back pending under the same MAC.

What could go wrong and how to see it: the child never placed (check the
DX010's `payload-last.json` for the MAC in port 2's `mac_table` and
`lldp_table`); a write on the wrong cage (the journal names `cage 2 lanes`
and Ethernet4-7 only); the parent's own ports touched by the child's push
(they are not in the lane scope; the replay asserts it).

## 16. Automatic lane switches (spec and build, 2026-11-16)

Status: **built 2026-11-16** from the spec below; §16.10 is what the build
did differently and what ran live. Clint, 2026-11-16: the lane switch is to
appear when a breakout cable or a QSA is detected, without a config entry.
This section is what to build; it rests on the breakout-cable run of the
same day (`docs/breakout-lag.md` §7, `docs/drivers/sonic.md` §10.3) and on
the questions that run's session answered afterwards (recorded where they
are used).

### 16.1 The rule

Every split cage of a parent that can present lanes (`LaneProvider`) gets a
lane switch, started by the bridge itself. It informs as a pending `USFXG`
like any unadopted device. **Nothing about the parent changes until the
controller adopts it**: the cage stays the fold it is today (one port, its
lanes' form, its settings on every lane). Adoption is the hand-over: from
then on the lanes are the lane switch's (§0's "owned" table) and the cage on
the parent keeps only its mode and admin state. Forgetting the lane switch
in the controller hands the lanes back.

**The adoption needs no operator (since 2026-11-17, §16.12).** As specified
and built on 2026-11-16 the operator's Adopt was the consent: a lane switch
stayed pending until someone adopted it. Clint withdrew that rule on
2026-11-17: "this should be automatic for lane switches that are connected
to an already adopted switch", and "it doesn't need permission when a
breakout dac is inserted". The parent's own adoption is the consent, and it
covers the parent's cages. So a pending automatic lane switch whose parent
is adopted is adopted by the bridge, through the controller's API, by its
exact MAC. A parent that is pending itself adopts nothing; its lane
switches follow once it is adopted.

A **Forget** in UniFi hands the lanes back, and the lane switch is then
adopted again by the same rule while its cage is split and its parent is
adopted (§16.12). Clint, asked on 2026-11-17 whether that was right: "yup, that sounds correct tbh. if you want to really forget it unplug it".
There are three ways not to have a lane switch adopted: **unplug the
breakout** (the cage is whole again; since 2026-11-18 the bridge then
stops the lane switch, forgets its record and removes its state by itself,
§16.13), a parent's **`lane_switches:
manual`** (every one of its lane switches pending until adopted by hand,
the rule of 2026-11-16), and **`lane_switches: off`** (§16.4: none
started). A declared `driver: breakout` entry keeps
working as built (attached at start, adopted or not; since 2026-11-16 with
the hand-over's reset to Auto and a logged Forget, §0) and wins over the
automatic one for its cage.

### 16.2 What "detected" means

- **The trigger is the split, not the cable.** A cable's EEPROM cannot
  always say it is a breakout: a QSFP28-to-4xSFP28 DAC coded `100GBASE-CR4,
  25GBASE-CR CA-25G-L ...` reads the same as a straight 100G DAC
  (`sonic.md` §10.9). What the bridge can know is that the cage *is* split.
- **Detection is what splits a cage by itself**: the module rule (§10.9,
  `moduleSpeed`/`moduleRuns`). On Auto, a cage whose module runs only split
  layouts (the `CA-25G-S` and `CA-25G-N` codes, `4 x 10GBASE-SR`) is split
  to the module's native layout. That rule exists; its FEC half wrote live
  on 2026-11-16, its split has never run live (the day's split came from a
  REST save, see below). A cage split any other way counts the same.
- **From the UI, Auto is the only way to a first split.** The port drawer
  sends a `fec_mode` with a forced 25G and the controller refuses it on a
  QSFP28 port, which a whole cage always is (`breakout-lag.md` §7.1). A
  REST save without `fec_mode` is the other way in.
- **The module must have been read, and xcvrd misses one inserted after
  boot** (DX010, 2026-11-16: the platform API says present and `sfputil
  show eeprom` reads it, STATE_DB has no `TRANSCEIVER_INFO`; it lasts until
  an xcvrd restart, a reboot or a breakout; root cause open in the
  register). So on that day Auto could not have split the cage. §16.6
  closes the gap from the driver's side.
- **A QSA** (an SFP or SFP28 in a QSFP cage through an adapter) would join
  the module table as "runs only split, one usable lane", and its lane
  switch would report lane 1 and three empty slots. **Not built: no QSA has
  been in the switch, so there is no record to build from** (the platform
  reads every cage as a QSFP; an SFP behind an adapter answers with an
  SFP's identifier and layout, so the compliance code may not be where the
  SFF-8636 reader looks). It waits on its capture (§16.9).

### 16.3 Lifecycle

| Event | The bridge | The parent's cage | The controller |
|---|---|---|---|
| a cage is split (by the module rule, a push, or by hand) | starts a lane switch for it within one watch interval; one interval later, if the parent is adopted, asks the controller to adopt it by its exact MAC (§16.12; not with `lane_switches: manual`, or without a controller API) | fold, unchanged, until the adoption | a pending `USFXG`, adopted within about a minute |
| the controller adopts it (the bridge's request, or the operator's Adopt) | attaches it (`AttachLaneSwitch`) when the adoption handshake completes; removes a Forget's mark | owned: QSFP28 form, the child's MAC and LLDP entry, only mode and admin state applied | placed under the cage; seeded from the lanes; the first push held as for any device |
| the operator forgets it | detaches it (`DetachLaneSwitch`) when the session falls back to pending, then asks for its adoption again at the watcher's pace (`manual`: does not) | fold again until the re-adoption; the cage's own settings go back on the lanes at the next plan | pending again (same MAC), adopted again within a minute or two; to be rid of it, unplug the breakout (or join the cage): the bridge then retires it (§16.13) |
| the cage is joined | since 2026-11-18 (§16.13): after four joined reads of the parent over two minutes, stops the child, detaches it, forgets its record by its exact MAC (`api.err.DeviceBusy` retried) and removes its state directory; `manual`, no API, or a declared one: stopped (and an automatic one detached) only. Before: nothing, its collect failed "not split" for good | whole, the parent's | the record gone (automatic); disconnected, placement kept (the others) |
| the cage is split again | a retired one: a fresh lane switch, pending, then adopted with defaults; a stopped one (`manual`, no API, declared) starts again from its state file | owned again once adopted (a stopped adopted one at once) | a new pending `USFXG` (retired), or connected again |
| the bridge restarts | an adopted child is attached **before the parent's loop starts** (the race §0 describes), unless the first snapshot reads its cage as one port: then it is not attached, and retired by the same count (§16.13); a pending one is started by the watcher | as before the restart | no change |

Until 2026-11-18 a lane switch, once started, was never stopped while the
process ran, and the bridge forgot nothing in the controller by itself;
§16.13 is the retire on a join.

### 16.4 Config, names, identity

- Device key **`lane_switches: auto | manual | off`** on the parent's entry
  (`internal/config`), default `auto`. Only with a config file: the flag
  form runs one device and starts none. `auto`: a lane switch per split
  cage, adopted by the bridge's own request once the parent is adopted
  (§16.12; it needs `controller.api_url` and the API key, and without them
  behaves as `manual` and says so once). `manual` (since 2026-11-17, the
  meaning `auto` had on 2026-11-16): a lane switch per split cage, pending
  until the operator adopts it. `off`: none.
- Name: `<parent's name>-cage<N>`; hostname the same. If another entry of
  the file already has that name and is not that cage's declared lane
  switch, the automatic one is not started (one log line).
- MAC: `devicemodel.LaneSwitchMAC(parent MAC, cage)`, computed by main and
  handed to both sides. State: `state/<name>/device.json` like any device;
  that file being adopted is what "an adopted child" means at start.
- Model `USFXG`. `control.ports` follows the parent's entry (`off` there is
  `off` here). No other option exists.
- Cages 1..99 (the PortChannel range, §5.2); a higher cage gets no lane
  switch, logged once.

### 16.5 Code

- **`internal/devicemodel/lanes.go`**: `LaneProvider` gains `SplitCages()
  []int` (the split cages of the last snapshot; nil before one) and
  `DetachLaneSwitch(cage int)`. Both parents implement them. Detach is the
  exact inverse of attach: the cage is the fold again (report and plan),
  and what the child left is handled by the existing rules for a lane
  switch that is no longer attached (§7c: a lane aggregate with members is
  left, with a note; an empty one in the cage's range is the parent's to
  delete).
- **`internal/drivers/breakout`**: the child no longer needs to be attached
  to answer. Its MAC comes from `options.mac` (main always sets it; a
  declared entry's default is computed the same way), and `Collect` fails
  only when the view's attachment names a *different* MAC. `Capabilities`,
  names and the snapshot are unchanged. Applying while unattached cannot
  happen (an unadopted device gets no push); `ApplyPorts`/`PlanPorts`
  refuse with a clear error if it does.
- **`internal/informloop`**: a hook beside `OnConnected` for the session
  returning to pending (`EffectFactoryReset`, the controller's
  `setdefault`), `OnUnadopted`. Confirm in the live run that a Forget of a
  connected device arrives that way; if the controller only stops
  answering, detect it the way the loop already tells an unadopted session
  and say which in §0.
- **`cmd/disunified/main.go`**: after a parent with `lane_switches` not
  `off` is opened and before its loop starts: attach every automatic child
  whose state file is adopted (and start it). Then a watcher per parent
  (every 15 s, in memory: `SplitCages()`): a split cage with no child
  running, declared or automatic, gets one started through the same
  `runOne` a declared entry uses, with the synthesized options of §16.4.
  The child's loop gets `OnConnected` → `AttachLaneSwitch` and
  `OnUnadopted` → `DetachLaneSwitch`, each logged with the cage and the
  MAC. `collectConfig` (`-collect-once`) starts none.
- **`internal/drivers/sonic`** and **`arista-eos`**: `SplitCages`,
  `DetachLaneSwitch`. On SONiC also the two items below.
- **A down port reports its configured FEC** (`lanePort`, SONiC). Today
  `FEC` is STATE_DB's operating value, absent on a down port, so a split
  cage whose lanes are configured `fc` is stored with no `fec_mode`. On a
  lane switch that shows FEC unticked, and a drawer save at 25G then pushes
  `disabled` over the module's `fc`. Rule: where the port has no operating
  FEC and CONFIG_DB has a `fec` field, report the configured mode (`none`
  as disabled); a port with no `fec` field reports none, as now. Basis: a
  real ECS's down SFP28 ports with a module report `fec_mode: "disabled"`,
  and its empty never-configured port reports none (read 2026-11-16; a down
  ECS port configured `fc` or `rs` was not seen).
- Docs as built: §0 gains the automatic path; `docs/install.md`'s config
  reference the key; `deploy/config.example.yaml` a comment;
  `docs/feature-map.md` and `docs/support-matrix.md` rows;
  `internal/drivers/breakout/CLAUDE.md`.

### 16.6 Reading a module xcvrd has not read (`docs/drivers/sonic.md` §11.36)

Without this, "a breakout cable is detected" is false for any cable put in
after boot on the DX010. **Capture first** (read-only, on the DX010 as it
stands: cage 2 holds a DAC xcvrd has not read): `sudo sfputil show
presence` and `sudo sfputil show eeprom -p <the cage's interface>`,
scrubbed with `sanitize-sonic.py` into the SONiC fixture directory, and a
fresh `collect.py` capture with cage 3 split and its module read (the
record: `type` `QSFP28 or later`, the compliance dict whose `Extended
Specification Compliance` is the `CA-25G-S` code, under every lane's key).

Then: for a cage with no `TRANSCEIVER_INFO` that the platform says is
present, the driver reads the EEPROM through `sfputil` and uses it exactly
as it uses xcvrd's record (the optic it reports, `moduleRuns`, the module
FEC). xcvrd's record wins as soon as it exists. Read-only, at start and
then at most one extra exec a minute, and only while some cage is present
and unread; one log line per cage ("port 2: module present but not read by
xcvrd; read through sfputil"). If `sfputil`'s output does not carry what
the rules need (the compliance code), stop at the log line and say so in
§11.36: the note still tells the operator why Auto did nothing.

### 16.7 The hand-over's stored override: check before relying on the flip

While the cage is the fold it reports SFP28, and the operator may have
saved a forced 25G with a FEC on the parent's port (the DX010's port 3
holds `autoneg false, speed 25000, full_duplex true, fec_mode fc-fec`
today). At adoption the parent reports that port as QSFP28 again, for which
the controller refuses that pair on a save. **Not known: whether the
controller re-validates an unchanged entry when another port is saved**
(the UI sends the whole `port_overrides` array with every save). If it
does, every drawer save on the parent fails with `port_idx 3` until that
entry changes.

- Check it live (§16.8 step 4) before anything is built for it.
- If saves pass: at attach, log once when the parent's push holds a forced
  speed below 40G for the owned cage ("port 3: a lane switch has the lanes
  now; set this port to Auto in UniFi -- its forced 25G keeps the cage
  split but cannot be saved again from the port drawer").
- If saves are refused: at attach, and only with a controller API the
  bridge can reach, the bridge resets that one port's override to Auto
  (`autoneg true`; `speed`, `full_duplex` and `fec_mode` removed), logged
  with the before and after; without an API, the log line above as a
  warning. Auto on an owned cage keeps its mode (the module's, or as it is
  for an empty cage), so the reset changes nothing on the switch. This is
  the one place the bridge would edit an operator's override; `CLAUDE.md`
  §2's rule for `internal/unifiapi` gets the exception written in.

Either way the capture `breakout.md` §14.1 has been waiting for comes out
of this run: the parent's `port_overrides` entry with its speed keys (from
`stat/device`) and the push that carried `switch.port.3.speed`/`.fec` (the
reply log on the switch), both scrubbed into
`docs/fixtures/controller-11.0.99/`.

### 16.8 Tests, then the live run on cage 3

Tests (real captures only): `SplitCages` and attach/detach on both parents'
captures; the fold before adoption and after a detach is byte-for-byte the
unattached report; the child answering unattached and refusing a different
MAC; main's start with an adopted and a pending state file (the adopted one
attached before the parent's first plan: the test is the parent's first
plan leaving the lanes alone); the watcher starting one child per split
cage and none for a declared cage or `off`; `OnUnadopted` from the recorded
`setdefault`; the configured FEC of a down lane on the new capture; the
`sfputil` read on its capture. `go vet ./... && go test ./...` and
`scripts/check-site-info.sh --staged` before every commit.

Live, on the DX010 (free to test on; its lock is `/tmp/dui-dx010.lock` on the switch,
`internal/drivers/sonic/CLAUDE.md`; cage 3 only, nothing is cabled to its
lanes; never the uplink):

1. The captures of §16.6 first, before any build is installed.
2. Install the build. Expect `dx010-cage3` started and pending, the DX010's
   own cycle writing nothing and its port 3 still stored as SFP28 with
   `fec_mode` now `fc-fec` (the down-port rule).
3. Adopt `dx010-cage3` by exact MAC (the run of 2026-11-16; since
   2026-11-17 the bridge asks for this itself, §16.12, and the step is to
   wait for it). Expect the attach line, placement
   under port 3 within a minute, port 3 stored as QSFP28, the child's four
   lanes SFP28 with `fc-fec`, port 5 the uplink with the DAC as its module,
   the first push applied or held as §15 step 2 describes, then a
   zero-change cycle on both loops.
4. **The override check (§16.7)**: from the drawer, rename another DX010
   port and rename it back. Refused with `port_idx 3`, or saved? Then save
   port 3 itself as Auto and confirm nothing is written on the switch for
   three cycles (the module keeps the split; never run before today).
5. On the child: save a 25G FEC (`fc-fec`) on a lane from the drawer, then
   10G and back. Expect each accepted and the lane batch in the DX010's
   journal (`breakout-lag.md` §7.3's first check).
6. The join from the drawer: force 100G on the DX010's port 3. Expect it
   accepted (QSFP28), the breakout in the journal, the child stale and
   shown disconnected. Then Auto on port 3: **the module rule's first live
   split** (`CA-25G-S` runs only split layouts), and the child back
   without a new adoption.
7. Forget the child: the detach line, port 3 the fold again (SFP28), the
   device pending. Adopt it again and leave it adopted, port 3 on Auto.
   (Since 2026-11-17 the bridge adopts it again by itself: §16.12.)
8. Record: both records at each step, the pushes and the override entry as
   fixtures (scrubbed), the journal lines; §0 and this section updated with
   what ran and anything that departed, with the reason.

### 16.9 Not in this build

(§16.10, after this list, is what was built and what the live run showed.)

- **The QSA half** (§16.2): needs a QSA with a module in a cage, read whole
  and split (`TRANSCEIVER_INFO`, `sfputil show eeprom`), then the table row
  and the one-lane lane switch. And a decision that is Clint's: a QSA has
  one far end, and the fold already serves it (one port, SFP28 form, FEC
  and 10G from the parent's drawer, verified 2026-11-16), so a five-port
  device with one used lane may be more than it needs.
- ~~Forgetting a retired lane switch~~: built 2026-11-18, §16.13 (a
  joined cage's automatic lane switch is stopped, forgotten and cleared).
- **xcvrd's root cause** (the register's entry); §16.6 reads around it.
- **Auto on an empty split cage**: stays split, as today (the register's
  open decision for the fold). With a lane switch adopted the join is a
  forced 100G on the parent's port, so the fold's missing way back does
  not arise there.
- The Arista's live run (§11b), when a cage of it is free: the same steps;
  its split cages get automatic lane switches by the same watcher.

### 16.10 As built, and the live run (2026-11-16)

Built from §16.1-16.8 and run live the same day on the DX010's cage 3
(image `igmp-202511.20261116-6c8eb1cf7`, Network 11.0.99, the bridge on the
switch, a QSFP28-to-4xSFP28 DAC coded `CA-25G-S`, nothing on the far ends).
**It works**: the lane switch appeared by itself, was adopted, forgotten and
adopted again, and the cage was joined and split from the parent's port
drawer. The run found four things the spec did not know; each is fixed and
was run again live.

**What the run found (and what was built for it).**

1. **The override check (§16.7): saves are refused.** With the lane switch
   adopted, port 3 reported QSFP28 while its override still held the fold's
   `autoneg false, speed 25000, full_duplex true, fec_mode fc-fec`. A
   rename of port 4 from the drawer answered "An error occurred while
   changing your settings": HTTP 400 `{"rc":"error","port_idx":3,"msg":
   "api.err.InvalidFecMode"}`. A REST save of the name alone was refused
   the same way: the controller checks every stored override on every save
   of the device. So the conditional reset was built: on the adoption's
   attach the bridge sets that one port to Auto (`unifiapi.CageToAuto`:
   `autoneg true`; `speed`, `full_duplex`, `fec_mode` removed; only for a
   forced speed below 40G), logged as `port 3: set to Auto in UniFi (was
   autoneg false, speed 25000, full_duplex true, fec_mode fc-fec)`; without
   a controller API it says what to set. Seen live at the second adoption;
   the parent's push that followed changed nothing on the switch. It runs
   at the adoption only, not when an adopted lane switch is attached at
   start (a start must not wait on the controller's API).
2. **The lane switch must not report its parent's address.** With the FEC
   refusal out of the way, the parent's save was refused again: HTTP 400
   `api.err.StaticIpAlreadyUsedByDevice`, `mac` the lane switch's. The
   DX010's IP Settings are static, and another adopted device reporting
   that address blocks every save of it. (The 2026-11-02 stub shared its
   parent's address and was placed; no save of the parent was tried then.)
   The lane switch now reports a link-local address of its own,
   `169.254.<1 + MAC octet 5 mod 254>.<MAC octet 6>`/16 on `eth0`
   (`breakout.Address`; the gateway and gateway MAC stay the parent's).
   Adoption, the connection and the placement under the cage were
   unchanged with it, and the parent's saves pass.
3. **A Forget arrives as `_type: setdefault`**, a top-level reply, not the
   `setdefault` cmd the session knew (it logged `UNHANDLED _type` and
   stayed adopted). Handled now as the cmd (`internal/device`), and that is
   what `OnUnadopted` hangs on, as specified. The controller sends it
   **once**, to the first inform after the Forget; after that it answers
   the old key with HTTP 400 and an empty body, for good. A lane switch
   that misses it (the build before this fix) stays adopted and attached
   and gets 400s; since §16.11 a run of those 400s is read as the Forget
   it missed.
4. **A `setdefault` has to drop the stored push** (every driver). The loop
   reconciles the applied push every cycle; a forgotten lane switch would
   have tried to write its old push to lanes it no longer owns and been
   refused each cycle. The session now clears the applied and pending
   push with the adoption, and the loop treats the next adoption's first
   push as a first push again.

**Other departures from the spec.**

- The child's identity: `options.name` beside `options.mac` (main passes
  the entry's name; unattached there is no attachment to read it from),
  and `EnsureVLANs` refuses while unattached as apply and plan do.
- The Arista's attach and detach replace its children map instead of
  changing it: a collect reads it outside the lock, and an attach can now
  come while the device runs.
- The fixtures of the day went into the existing directory of the image
  they were taken on (`sonic-igmp-202511.20261115-6c8eb1cf7/`), not a new
  one; the live run was on the next day's image.
- The `sfputil` read also runs every five minutes while no cage is present
  and unread (`sonic.md` §11.36 says why).

**The run, step by step** (§16.8's numbers; records, logs and screenshots
unscrubbed in `local-information/auto-lane-switch-20261116/`; fixtures:
`controller-11.0.99/replies-lane-switch-dx010-cage3.ndjson`, the parent's
`replies-dx010-lane-handover.ndjson`, `stat-device-dx010-lane-handover.json`,
`reply-setdefault.ndjson`):

| Step | Seen |
|---|---|
| 2 install | `lane switch dx010-cage3 (<MAC>) started for split port 3: pending` on the first watch tick; the parent's cycle `0 of 32 ports changed`; its port 3 sent as SFP28 with `fec_mode fc-fec` (the down-port rule) |
| 3 adopt by exact MAC (`cmd/devmgr adopt`) | CONNECTED about 20 s after the command; the attach line; placed under port 3 (`uplink_mac` the DX010, `uplink_remote_port` 3); the parent's port 3 QSFP28; the lanes SFP28 `fc-fec`; port 5 the uplink with the DAC as its module; 5 names and 4 ports seeded. **The first push was applied, not held** (below) |
| 4 override check | refused, then fixed: item 1 above. Port 3 on Auto with the lane switch attached: push applied, `0 of 32 ports changed`, nothing written in the following cycles, the cage stayed `4x25G[10G]` |
| 5 lane saves from the drawer | lane 1 at 25 GbE with FEC ticked and FC-FEC prefilled (from the reported mode): accepted, nothing to write. 10 GbE: accepted, `config interface speed Ethernet8 10000 ; config interface fec Ethernet8 none`, the other lanes untouched (one lane at 10G beside three at 25G configures; no link to prove it runs). Back to 25 GbE FC-FEC: accepted, `speed 25000 ; fec fc`. The push says `fec=cl-74` |
| 6 join and split | forced 100 GbE with RS-FEC on the parent's port 3 from the drawer: accepted (QSFP28), `config interface breakout -f -y Ethernet8 '1x100G[40G]'`, `fec=cl-91`. The lane switch's collect failed "not split": five cycles of a logged reconcile error, then its informs were withheld (one line every ten collects) and the controller showed it disconnected with its placement kept. Auto on port 3: **the module rule's first live split**, `breakout ... '4x25G[10G]'` with `fec fc` on each lane, and the lane switch answered again after 390 failed collects, connected, with no new adoption. (The cage sat joined for six and a half hours between the two saves; the session was idle, not the test's design.) |
| 7 forget and re-adopt | `cmd/sitemgr delete-device`: `setdefault received`, the detach line, the device pending on the default key about a minute later, the parent deleting the VLANs only the lane switch had listed. With the fold's forced 25G `fc-fec` put back on port 3 (REST, as the operator had it before), the re-adoption logged the attach and the reset to Auto (item 1) |
| restart | an adopted lane switch is attached before the parent's loop starts (`attached to port 3: it is adopted (its state file)`); both loops' first reconcile left the lanes alone |

**Not seen live.** The `sfputil` read (§16.6): the image install's reboot
came before the build was installed, and xcvrd reads every module at boot,
so no cage was present and unread. The read script itself was run on the
switch before the reboot and printed the fixture's bytes (`sonic.md`
§11.36). The Arista parent, and a lane with a far end.

**The first push after an adoption was not held when its only change was
tagging VLANs the parent had pruned (found at each of the three
adoptions, fixed and run again live the same night).** The lane switch's
first push is the controller's default for unseeded ports: Allow All over
every site network. The parent deletes the VLANs its own push does not
name, so before the adoption the switch had none of the ten. The loop's
first-push hold plans before `EnsureVLANs` runs, and SONiC's plan read
Allow All as the VLANs already on the switch and dropped a membership of
a VLAN it did not have: it saw no change and let the push through.
`EnsureVLANs` then made the ten VLANs and the apply tagged all of them on
every lane, until the seeded push took them off again 18 to 60 s later.
Nothing was cabled; on a lane with a host that was up to a minute of VLANs
the port was not carrying.

The fix (`devicemodel.VLANPlanner`, `LaneVLANPlanner`): the hold, and the
fresh-port withholding beside it, plan with the push's VLAN list as if
`EnsureVLANs` had run -- each VLAN present and the list what Allow All
tags, in the plan's copy only. The same order applied to a SONiC device's
own first push and fresh ports (`PlanPorts`), which got the same fix. The
Arista parent never had the gap: on EOS Allow All is the trunk's own mode,
diffed against the port, never against the switch's VLANs (a lane already
an Allow All trunk carries a VLAN made later; its seeded push is Allow All
too, so no window opens). Proxmox's plan does not depend on the bridge's
VLANs and its `EnsureVLANs` creates nothing. Replayed from the recorded
adoption (`replay_lane_first_push_test.go`).

Live on 0.0.0+20261116.eaf1612 (22:44-22:50 MST): the Forget, the parent
`deleting VLANs [2 8 9 10 69 1000 2000 3000 4000 4010]`, the lane switch
pending; `cmd/devmgr adopt` by exact MAC; CONNECTED 22:49:01 with the
attach, `4 ports seeded`, then **`HOLDING the first push after adoption
(system_cfg d26fde79faba1ed5): it would change 4 ports [1 2 3 4]`**; the
parent meanwhile `has not applied a push yet; no VLAN is deleted`; the
seeded push at 22:50:24 `created 10 VLANs` and `applied ... 0 of 5 ports
changed`. A watch of the lanes' `VLAN_MEMBER` rows, once a second from
before the Forget to after the seeded push, saw `Vlan4094` alone on
Ethernet8-11 throughout: no lane gained a VLAN. The window is closed. Port
3 stayed on Auto (it held no forced speed, so no reset ran).

**Found and left open** (the register has each):

**Closed since (2026-11-16, the same night).**

- **A missed `setdefault`** left a forgotten lane switch attached (item
  3): §16.11.

- **The split in step 6, and the note after it.** Two faults, one batch.
  The module rule's split (Auto saved on port 3, 21:09) wrote the cage's
  intent on all four lanes but LLDP-MED on lanes 2-4 only: lldpd forgets a
  deleted port's custom TLVs, and the plan's copy of the switch kept the
  joined `Ethernet8`'s TLV for the new lane 1 of that name. The next
  collect saw the new layout; the split was the driver's own write, which
  `PlanPorts` leaves out, so the loop took port 3 for a port the
  controller knew nothing about. Its plan would indeed write one thing
  (lane 1's TLV), so the note was true in what it said would change and
  false in calling the port new. The port was then withheld every cycle
  without another line, until the restart at 21:22 cleared that state and
  the first reconcile wrote `lldpcli configure ports Ethernet8 ...` ("1 of
  32 ports changed", the register's item 5). Fixed both ways: a breakout
  forgets the TLVs of every interface it deletes or makes in the plan's
  copy (`applyBreakout`), and a driver whose own rule can split or join
  says so (`devicemodel.LayoutPlanner`: sonic's `PlanLayout`, and the
  Arista's since 2026-11-17), so the loop
  logs the layout as the controller's. The replay is
  `TestReplaySonicDX010LaneCageResplit` (the parent's recorded join and
  Auto, `replies-dx010-lane-handover.ndjson` records 3-4, over
  `collect-split-dac.txt`), and `TestBreakoutPutsLLDPMEDOnEveryNewInterface`;
  the FixtureRunner forgets the TLVs at a breakout as lldpd does. An owned
  cage's LLDP-MED is the cage's, on every lane (the table in §0): that was
  meant, and lane 1 was the one the stale copy hid. Fixture-tested; not run
  live again (it needs a join and a split of cage 3, which would disturb
  `dx010-cage3`). **The rest of that copy** (2026-11-17,
  [`sonic.md`](sonic.md) §11.38, live on cage 26): the egress limit's
  `PORT_QOS_MAP` had the same fault on lane 1, and a breakout on a switch
  with any egress limit, or of an isolated port, did not run at all. One
  `forget` now drops every remembered per-interface write a breakout ends;
  the shapers are held out of CONFIG_DB across it, and the cage leaves the
  isolation group first.
- **A declared entry's hand-over and Forget** (§0, the decision and what
  was built). Fixture-tested only.

### 16.11 A Forget the bridge missed (2026-11-16)

The controller sends a Forget's `setdefault` once (§16.10 item 3). A lane
switch whose bridge is down at that moment (a restart, a package install)
comes back with its adopted state file, is attached before its parent's
loop starts (§16.5), and is refused on every inform from then on: the cage
stayed the lane switch's, its own settings were not applied to the lanes,
and nothing in UniFi could change that. The way out was removing
`state/<name>/device.json` by hand.

**What an HTTP 400 on a known key means.** Every reply log there is was
read for it: the fixtures, and on their hosts (status lines only, nothing
copied off whole) the deployed reply logs of nine bridges in the container
(2026-09-20 to 2026-11-16) and the DX010's own two. About 500 000 informs
on adopted keys, across controller restarts, the 10.6.109 and 11.0.99
upgrades, and the four failed 11.0.97 migrations with their rollbacks
(2026-11-12 and 11-13, 09:29 UTC each night):

| Seen | When | Meaning |
|---|---|---|
| 400, empty body, on the **adopted** key | only after a Forget: the lane switch, three informs over 2 min 28 s after its `setdefault` (2026-11-16, until its state file was removed) | the controller no longer knows the key |
| 400, empty body, on the **default** key | for 24 s to 100 s after a Forget, then 404 (the Arista 2026-09-20, proxmox-1 the same day, ups-1 2026-09-27: 2 to 10 informs) | a just-forgotten device, not yet pending |
| connection refused, reset, EOF, deadline, 503 | every controller restart and upgrade (the PDU's 2026-10-01: four refusals over 4 min 39 s, one 503, then 200; the Arista across 11.0.97's install: one refusal, then 200) | the controller is down or starting; the adopted key is answered 200 again as soon as it is up |
| 400 with a body, `invalid inform_ip` | never in a reply log (`protocol-connection-points.md` §2) | the inform is malformed; not a key |

So no adopted key has ever been answered 400 except after a Forget. What
is **not** captured: a controller restored from a backup older than the
adoption, or a device moved to another site (both would refuse the key,
and both mean the device is not adopted there either).

**The rule** (`internal/informloop/rejectedkey.go`): three empty-body
HTTP 400s in a row on informs sent on the adopted key, over at least two
minutes from the first, are the Forget's `setdefault`. The loop applies
`{"_type":"setdefault"}` through the session exactly as if the controller
had sent it: the key and the stored push dropped, back to PENDING on the
default key, `OnUnadopted` (the detach). The reply log marks the record
`"inferred": "setdefault"`. Any other answer ends the run; an inform with
no answer at all neither counts nor ends it. The count is the recorded
run; the time keeps a restarted bridge's 10 s start-up cadence (it has no
interval from the controller yet) from reaching three in 20 s.

**Only lane switches act on it**, automatic and declared (main sets
`ForgetOnRejectedKey` for a `driver: breakout` entry). Every other device
logs the run once as a WARNING, with the way out, and keeps its key. A
wrong "forgotten" costs a lane switch one click (Adopt); on a real switch
it drops the adoption, and the evidence is one site's controller. An
automatic lane switch is detached; a declared one stays attached, as on a
Forget it did receive (§0), but is pending in UniFi again, where Adopt
gives its lanes their settings back: without the rule it stayed on a
refused key, and no Adopt could reach it.

**Tests** (`internal/informloop/replay_lane_rejected_key_test.go`): the
recorded forget with its `setdefault` withheld (released on the third
400, nothing written from then on, the next inform on the default key);
the live run below (released on the 13th, at 2 min 3 s, not before); its
400s on a device without the rule (one warning, the key kept);
two controller restarts from the deployed logs (status lines,
`controller-10.6.109/statuses-*.ndjson`; whether the console ran 10.6.106
or 10.6.109 on 2026-10-01 is not recorded: never released); the default
key's 400s after the 10.6.106 Forget (nothing changes).

**The live run** (DX010 cage 3, 2026-11-16 23:04-23:15 MST, Network
11.0.99, package 0.0.0+20261116.5f75290; the reply log's slice, scrubbed:
`controller-11.0.99/replies-lane-switch-dx010-cage3-missed-forget.ndjson`;
unscrubbed in `local-information/lane-forgotten-20261116/`):

| Step | Seen |
|---|---|
| stop the service, Forget by exact MAC (`cmd/sitemgr delete-device`), start | the record gone from `stat/device` 15 s after the Forget; the bridge down 44 s. **The `setdefault` was not missed**: the first inform after the start got it (`setdefault received`, the detach line, 404 on the default key 10 s later), though the record had been deleted half a minute before |
| stop, put back the adopted state file kept from before the Forget, start | the missed case as a bridge that never saved the reset leaves it (the build before §16.10's fix, a crash between the reply and the save, a restored state directory): attached from the state file, then `inform got 400` every 10 s, 13 of them, then `refused this device's key 13 times over 2m3s ... treated as that setdefault`, `forgotten (the setdefault missed) ... back to PENDING`, the detach line, and HTTP 404 on the default key at the next inform. The record pending (state 2), the parent's port 3 reported SFP28 (the fold) with its override on Auto, and the parent's next cycle pruned the ten VLANs only the lane switch's stale push had named |
| adopt by exact MAC (`cmd/devmgr adopt`) | CONNECTED 11 s after the command, the attach line, the first push held as a first push (`would change 4 ports [1 2 3 4]`), the seeded push applied `0 of 5 ports changed`. End state as found: adopted, placed under port 3, the parent's port 3 QSFP28 on Auto, cage 3 `4x25G[10G]` |

**What the run taught.** A Forget made while the bridge is down for under
a minute still reaches it: the controller keeps the `setdefault` for the
MAC's next inform after deleting the record. How long it keeps it is not
captured (a longer stop takes the DX010's own bridge down with it), so the
rule stays for the cases that do lose it. On a refused key the stale lane
switch went on reconciling its old push for its two minutes (it made the
ten VLANs its push named, which the parent then pruned), and its
provisioner's lookup of a device the controller no longer lists asked
`PUT rest/device/` with no id (`api.err.IdRequired`) and retried; neither
wrote anything to a port.

### 16.12 The bridge adopts its own lane switches (2026-11-17)

**The rule.** §16.1: Clint withdrew the consent rule on 2026-11-17 ("this
should be automatic for lane switches that are connected to an already
adopted switch"; "it doesn't need permission when a breakout dac is
inserted"). The parent is adopted, the cage is the parent's, and the lane
switch is the bridge's own device with a MAC the bridge made: nothing is
left for an Adopt click to say.

**What the watcher does** (`cmd/disunified/lanes.go`, `adoptPending`, on the
15 s tick that starts lane switches). For each split cage's lane switch
whose state file is not adopted, one watch interval after it was first seen
so (it has to inform before the controller lists it), it asks the
controller to adopt it when all of these hold; each reason it does not ask
is logged once:

| Condition | Otherwise |
|---|---|
| the parent's entry is `lane_switches: auto` | `manual`: pending until the operator adopts it |
| a controller API is configured (`controller.api_url` and the key, `DUI_UNIFI_API_KEY`) | pending, as before 2026-11-17; the log names what to set |
| the parent's own state file is adopted | pending; asked for once the parent is adopted |

**The request** is `unifiapi.AdoptPending`: `stat/device` is read, and only
if the controller lists **that MAC** as pending (no `_id`, `adopted:
false`; `controller-11.0.99/stat-device-lane-switch-pending.json`, an
automatic lane switch beside its adopted parent) it posts `cmd/devmgr
{"cmd":"adopt","mac":<that MAC>}`, the command the runbooks above used by
hand. The MAC is the one main derived for the cage
(`devicemodel.LaneSwitchMAC`). The bridge has no call that adopts anything
else, and must never get one: a site's pending list also holds devices that
are not the site's. A device the controller holds a record for is not asked
for (`ErrNotPending`: a lane switch whose state file was lost while the
controller still has it adopted; forget it in UniFi, and it is pending and
then adopted again), nor one it does not list (`ErrNotListed`, retried).

**Pace.** A request the controller took is repeated after 2 minutes if the
lane switch is still unadopted (the handshake takes 10 to 25 s), a failed
one after 30 s; each pause doubles, up to 10 minutes. A failure is logged
when its reason changes, not on every try. The hand-over is unchanged: the
adoption handshake calls `AttachLaneSwitch` and `handOverCage` as it did
for an operator's Adopt.

**A Forget is followed by a re-adoption.** A Forget hands the lanes back
and leaves the lane switch pending; the watcher sees it unadopted on its
next tick and asks for it on the one after, then at the pace above. For a
minute or so after a Forget the controller answers the default key with
HTTP 400 and does not list the device as pending (§16.11's table), so the
first requests are logged as not listed and retried at 30 s and 1 min; it
cannot spin. Clint chose this on 2026-11-17, asked whether a lane switch
that is forgotten should simply be adopted again: "yup, that sounds correct tbh. if you want to really forget it unplug it". So **to be rid
of a lane switch, unplug the breakout** (or join the cage from the
parent's port): the cage is whole, the lane switch's collect fails "not
split", it stops informing, and its record shows disconnected; then forget
that record, and nothing adopts it again, since a whole cage asks for no
adoption. (Since 2026-11-18 the bridge does that Forget itself, a few
minutes after the join, §16.13.) `lane_switches: manual` keeps every lane switch of a parent for
the operator to adopt, `off` starts none. The build of fabc176 kept a
Forget in a mark file, `state/<name>/forgotten`, and held the lane switch
pending while it was there; that was withdrawn the same evening, and a
file left by that build is ignored. A Forget is refused with
`api.err.DeviceBusy` while the emulated firmware update the lane switch
asks for after its adoption runs (about two minutes, below).

**Declared lane switches are not adopted by the bridge.** The rule does not
fall out for them: a declared entry is started by `runConfig`, not by the
watcher, and it is attached at start whether adopted or not (§0), so its
adoption decides only who applies the lanes' settings. It is still adopted
by hand, by exact MAC. Not built; nothing was asked for it.

**Tests.** `internal/unifiapi/adopt_test.go` (the captured list: one
command for the pending MAC and nothing else; none for the adopted parent
or an unlisted MAC; a refused command is an error) and
`cmd/disunified/lanes_test.go` (a pending lane switch of an adopted parent
is asked for by its exact MAC, once, and again after two minutes; a pending
parent's is not, and is once the parent is adopted; no API; a forgotten one
is asked for again one tick after the detach, then paced while the
controller does not list it; a stale mark file holds nothing back;
`manual`; a failing request is retried about ten times an hour and logged
once per reason).

**Live (2026-11-17 20:43-21:05 MST, Network 11.0.99; the DX010 on package
`0.0.0+20261117.fabc176`, the container rebuilt from the same commit; that
build still kept a Forget's mark, so the Forget rows below are of the
withdrawn rule).**
Records unscrubbed in `local-information/auto-adopt-20261117/`.

| Step | Seen |
|---|---|
| install on the DX010 | `dx010-cage3` resumed adopted and attached from its state file; both loops `0 of 32` / `0 of 5 ports changed` |
| split the DX010's empty cage 26 (a forced 25G on its port by REST, no `fec_mode`) | 20:47:10 `lane switch dx010-cage26 ... started ... pending`; 20:47:25 `asked the controller to adopt it, by its exact MAC`; 20:47:30 `authkey adopted from mgmt_cfg`; 20:47:40 CONNECTED, the attach line, `port 26: set to Auto in UniFi (was autoneg false, speed 25000, full_duplex true)`, the first push held, the seeded one applied `0 of 5 ports changed`; placed under port 26 by 20:51 (after the controller's offered update, which it took by itself) |
| a save of each parent | the DX010's port 27 renamed and back: `rc ok`; the Arista's whole `port_overrides` saved unchanged: `rc ok` |
| the container rebuild (the Arista's `arista-cage50`, pending since the cage was split) | 03:50:16 UTC started pending, 03:50:31 asked for, 03:50:46 CONNECTED and attached to port 50, `0 of 5 ports changed`; placed under port 50 (`uplink_remote_port` 50). **The first adoption of an Arista lane switch**: the Arista logged no apply and no write after the attach (its last line `0 of 54 ports changed` at the start). The test cage has no module, so no lane is up and the hand-over found no forced speed to reset |
| Forget `dx010-cage26` (`cmd/sitemgr delete-device`, exact MAC; `api.err.DeviceBusy` while the update ran, then ok) | `setdefault received`, the detach line with its "stays pending" sentence, the mark `state/dx010-cage26/forgotten` written; 23 s later `stays pending: it was forgotten in the controller` once; still pending 3 minutes on, no request |
| adopt it by hand | the attach line, the mark gone |
| clean-up | forgotten again, port 26 forced to 100G (the join, `1x100G[40G]`), its override put back as found, the mark removed: the cage is a free test cage again, its old lane switch a pending record that no longer informs |

**The re-adoption, live (2026-11-17 21:10-21:27 MST, the DX010 on
`0.0.0+20261117.2273088`, the container on the same commit).** Cage 26
split again by a forced 25G at 21:11:13: started pending 21:11:54, asked
for 21:12:09, attached 21:12:24 (port 26 reset to Auto). Forget at 21:12:32
answered `api.err.DeviceBusy` (the update), at 21:12:47 ok. 21:13:49
`setdefault received` and the detach line ending "it is adopted again by
the same rule while the cage is split"; 21:14:09 "the controller does not
list this device" (the default key's 400s after a Forget), logged once;
21:14:54 asked again; 21:17:01 CONNECTED and attached to port 26 again, the
first push held and seeded as at any adoption. No `forgotten` file
anywhere. Then the way to be rid of one: port 26 forced to 100G (the join)
at 21:17:16, the lane switch's collect "not split", informs withheld after
five failures (21:25:35), the record disconnected (state 0) by 21:26:06,
and a Forget of that record removed it from `stat/device` outright, with no
pending entry left (the earlier run, which forgot a connected lane switch
before joining the cage, left one pending until its informs stopped). Its
state file on the switch still says adopted: if the cage is split again it
is attached from it, refused, released by §16.11's rule about two minutes
later, and adopted again.

Untouched throughout: the neighbour's pending access point (`state` 2,
`adopted: false` before and after; no command named its MAC).
`dx010-cage3`, the DX010 and the Arista stayed adopted and connected.

### 16.13 A joined cage retires its lane switch (2026-11-18)

**The rule.** Clint, asked on 2026-11-18 whether a lane switch whose cage
is no longer split should forget itself from UniFi too: "build it" (the
shape below, automatic lane switches only). Until then a joined cage's
lane switch ran on: on the DX010 cage 26's ran for 11 hours, 490 failed
collects ("cage 26 of <switch> is not split"), its informs
withheld, its record forgotten and its state cleared by hand. §16.11's
rule for a refused key never fired, because it sent no inform.

- **The trigger is the cage, not the cable.** The parent's snapshot reads
  the cage as one port: joined by the operator's forced speed on the
  parent's port, or by the module rule when a module that cannot run split
  is seated. A cable that runs whole or split keeps a split made for it,
  and an empty split cage stays split (§16.9), so neither fires anything.
- **Only on a positive read, four collects in a row over two minutes.**
  `devicemodel.LaneProvider.CageLanes(cage)` (both parents) answers the
  cage's port count as the last collect read it, with that snapshot's
  time, and 0 when it cannot say: no snapshot, no such port, the fold and
  its lanes disagreeing (the read right after this device's own plan split
  or joined the cage, before the next collect: the Arista drops a joined
  cage's lanes at the apply), or, on SONiC, a collect taken while the
  switch was still starting (`starting.go`, `docs/drivers/sonic.md`
  §6.4.2). The watcher (`cmd/disunified/lanes_retire.go`) counts a read
  only from a snapshot newer than the last one it looked at, so a failed
  collect, a parent that is not answering and a tick with nothing new count
  nothing. Four joined reads, spanning at least two minutes by the
  watcher's clock and no two more than three minutes apart, retire; any
  other new read (split, 0) starts the count again. **Why these:** a
  parent's own split or join runs in one batch under its write lock, so no
  collect sees it half done; what one read cannot rule out is a breakout
  made by hand, whose CLI can take a minute (a refused one bails after
  60 s, `docs/drivers/sonic.md` §11.38). Two minutes is past that and is
  the span §16.11's rule takes for the same reason; four reads keep a
  quickly collecting parent (10 s at start) from reaching it on one long
  read's worth of time; three minutes is the lane switch's own `max_age`
  (the parent was not answering). A restart or a reboot starts the count
  from nothing.
- **The retire of an automatic lane switch** (`lane_switches: auto` and a
  controller API): its loop is stopped (`options.halt`, the run's context
  cancelled; the loop has returned before anything else happens), the
  lanes are handed back by `DetachLaneSwitch`, the path a Forget takes
  (§16.10-16.11), its record is forgotten in the controller, and once the
  controller holds no record for it its state directory
  (`state/<name>/`: `device.json`, `layout.json`, the driver's files) is
  **removed**, not set aside: the key in it is dead after the Forget, and a
  file left behind is exactly what a later start or split would resume
  from. Its reply log (`inform-log/<name>/`) stays, as every device's does.
- **The Forget** is `unifiapi.ForgetLaneSwitch`: `stat/device`, and only
  for a record with exactly that MAC, a record id and the model `USFXG`,
  `cmd/sitemgr {"cmd":"delete-device","mac"}`. Only `meta` is read from
  the answer (it carries the whole stored record, `x_authkey` included);
  the log line has the HTTP status and `meta`. `api.err.DeviceBusy` (the
  emulated update after an adoption, §16.12) is retried after 30 s, each
  pause doubling to 10 minutes, the reason logged once; the state is kept
  until a Forget is taken or the controller lists no record (one forgotten
  by hand, or only pending), so a bridge restart in between finds the
  adopted state file and retires it again. A record of another model with
  that MAC is never forgotten (logged, asked again after 10 minutes).
- **After the Forget** the cage asks for no adoption while it stays joined
  (the watcher asks only for split cages' lane switches, §16.12), and the
  lane switch, never informing again, never gets the Forget's
  `setdefault`. A later split is a fresh lane switch: no state file,
  pending, adopted by the bridge's own request, a new key, the controller's
  defaults. **What the Forget costs:** the lane switch's names, VLANs and
  port profiles in UniFi go with its record; a breakout cable put back is
  adopted with defaults and seeded from what the lanes then run.
- **`lane_switches: manual`, and an automatic one without a controller
  API: stopped and handed back only.** Decided here from §16.12: `manual`
  is the rule that the operator adopts, so the operator forgets too; the
  bridge has no say over a record it did not ask for. Its state file and
  its record (disconnected) are kept; a split starts it again from the
  state file, attached as at any start. Without an API the bridge cannot
  forget, so it does the same and says to forget the record by hand.
- **A declared lane switch (`driver: breakout`) is stopped only**: no more
  failing collects, one line, and it stays attached (the file declares
  it, §0), its state and its record left alone; a split starts it again
  (`declaredLane.respawn`, the same `runOne` options). The watcher exists
  for a parent with declared lane switches even under `lane_switches:
  off`, for this alone.
- **At a start** (`startAdopted`), an adopted automatic lane switch whose
  cage the parent's first snapshot reads as one port is not attached and
  not started; that snapshot is its first joined read, and three more over
  two minutes retire it as above. A split before then starts it from its
  state file, attached. (Until this build every adopted state file was
  attached and started, split or not, which is how cage 26's ran for 11
  hours.)

**Tests** (real captures only). Parents:
`internal/drivers/sonic/lanes_retire_test.go` (the DX010 with cage 3 split,
`collect-split-dac.txt`: split 4, whole 1, no port 0; the join through the
parent's plan reads as the old collect until the next collect, then 1;
a collect while the switch is still starting reads 0) and
`internal/drivers/arista-eos/lanes_retire_test.go` (the 7160's cage 50,
`module-layout-20261117/` split-by-rule then joined: 4, not 1 after the
join's batch, 1 after the collect). Watcher,
`cmd/disunified/lanes_retire_test.go`, on the DX010 capture joined and
split again through the parent's own plan: the whole sequence (stopped at
the fourth read, forgotten once by its exact MAC, `device.json` and
`layout.json` gone, the parent's reconcile writing nothing, no adoption
asked while joined, a later split a fresh pending lane switch that is then
asked for); the count reset by a split and by a gap without collects, and
ten minutes without a collect retiring nothing; a split cage never; both
halves of the count deciding (13 reads at 10 s, 4 at 70 s); DeviceBusy
twice then taken, the state removed only then, the reason logged once; no
record; `manual` and no API (stopped, state kept, resumed attached on a
split); declared (stopped, attached, nothing forgotten, started again on a
split); the start-up case (not started, retired after the count; split
before the count: started attached); the Arista parent end to end.
`internal/unifiapi/forget_test.go` against the live run's reduced
`stat/device` (`controller-11.0.99/stat-device-lane-switch-adopted.json`)
and its recorded answers (`forget-lane-switch.json`): exactly one POST for
the lane switch's MAC, none for the parent (another model) or an unlisted
or pending MAC, DeviceBusy as `ErrDeviceBusy`, and no error or log text
that quotes the answer's record.

**Live (the DX010's empty cage 26, 2026-11-18 08:57-09:51 MST, Network
11.0.99, package `0.0.0+20261118.21b2cb7`).** Unscrubbed records in
`local-information/lane-retire-20261118/`.

| Step | Seen |
|---|---|
| install | both devices resumed adopted, `0 of 32` / `0 of 5 ports changed`; no record or state for cage 26's lane switch (the old one forgotten and set aside by hand that morning) |
| split (a forced 25G on port 26 by REST, no `fec_mode`) | 09:00:43 started pending, 09:00:58 asked for, 09:01:13 CONNECTED and attached, port 26 set to Auto, seeded, `0 of 5 ports changed` |
| a Forget by hand 26 s after the adoption (meant as a probe for the busy answer) | taken: HTTP 200, `rc ok`, one record in `data` (not kept); the `setdefault` reached the bridge at 09:02:48 (the detach line), the re-adoption followed by the §16.12 rule (asked 09:04:43, CONNECTED 09:06:30, seeded, the first push held then applied) |
| a name (`retire-test`) and VLAN 4000 untagged on lane 1 in the controller | the lane plan wrote the description and moved `Ethernet100` from Vlan4094 to Vlan4000, `1 of 5 ports changed` |
| join (a forced 100G on port 26 by REST) at 09:09:30 | the parent's breakout to `1x100G[40G]` at 09:10:31 (`1 of 32 ports changed`); the lane switch's collects "not split"; **09:16:13 stopped** ("4 collects in a row over 4m0s"), its loop returned, detached; its Forget answered **HTTP 400, `rc error`, `api.err.DeviceBusy`** (9 min 43 s after its adoption; the record in state 5, version 7.4.1.16850, no update requested); the retries at 30 s, 1, 2 and 4 min after were refused the same way (logged once) |
| the record, disconnected (state 0) | a Forget by hand at 09:26:38 (a probe that turned out to be a Forget): taken, HTTP 200. The bridge's next retry (09:32:43): `UniFi holds no record for it`, `state directory removed`. The parent wrote nothing after the join's batch (its last write l2d's config at 09:12:09); CONFIG_DB, APPL_DB, STATE_DB and ASIC_DB's host interfaces held `Ethernet100` alone for the cage, no `PortChannel26xx`, no mirror, no description; the VLAN list is `dx010-cage3`'s |
| split again at 09:33:16 | a fresh lane switch: 09:36:28 started pending, 09:36:43 asked for, 09:36:58 CONNECTED, port 26 set to Auto, seeded, `0 of 5 ports changed`; the controller's record with UniFi's defaults (lane 1 `Eth26/1` on Default, no VLAN 4000) |
| join at 09:37:45, then a bridge restart at 09:46:15 (before the count) | (the Arista, the DX010's uplink, was reloaded by another session at 09:37:28 and the DX010 was unreachable 09:37:36-09:43:00, so the join's push came at 09:44:38.) At the start: `its state file is adopted, but port 26 reads as one port (the cage is joined), so it is not attached or started`; `dx010-cage3` resumed, `0 of 32` / `0 of 5`. **09:49:26 retired** ("4 collects in a row over 2m45s"), **forgotten by the bridge, HTTP 200, `rc ok`** (12 min 28 s after that adoption), state directory removed |
| clean-up | port 26's override put back as found (the whole list equal to the morning's), its push `0 of 32 ports changed`, `switch.port.26.stp.edge=auto`, cage 26 `1x100G[40G]`; no record for the lane switch in `stat/device` |

**What the run taught.** `api.err.DeviceBusy` is not "about two minutes"
(§16.12): one record was refused for at least 7 minutes, 10 to 17 minutes
after its adoption, with no update requested; the other was taken 12
minutes after. What the controller is busy with is not captured; the
retry pace covers it either way. A Forget of a record the bridge has
stopped is not a missed `setdefault`: the lane switch never informs again,
so nothing reads it.

### 16.14 A lane switch's name in UniFi (2026-11-18)

**The rule.** Clint, 2026-11-18: "when these auto adopt, they really need
a better name than Flex XG. Can we immediately rename it to {switch
name}-{cage}", then, of the DX010's lane switch, that it should be
`<parent name>-cage3`. So a lane switch's name in UniFi is
`<the parent's name as UniFi shows it>-cage<N>`.

**Why it stayed "USW Flex XG".** The bridge names every device at its first
provision (the adoption handshake, every start of an adopted one, a
layout change; `unifiapi.Provision`), but only over a name it recognises
as a controller default, and the controller's default for a `USFXG`
("USW Flex XG", read from the adopted record: `controller-11.0.99/
stat-device-lane-switch-adopted.json`) was not on the list
(`unifimodel.ControllerDisplayNames`). So every lane switch's provision
took that name for an operator's and wrote none.

**As built.** The name joins the list. For a lane switch (a device with a
parent, `breakout.Device.ParentMAC`/`Cage`), the provision reads the
parent's record by its MAC in the same call and names the lane switch
`<parent's name>-cage<N>` (`cmd/disunified/lane_naming.go`); without the
parent's record it names no device that time. One mechanism, the
provision every device runs. Only over a default ("USW Flex XG", the
model, the driver's own `<parent hostname> <cage label>`, which no lane
switch was ever given): an operator's name stays, and once named the lane
switch is not renamed when the parent is. The `-cage<N>` form matches the
bridge's own name for it (`config.AutoLaneSwitchName`), which is unchanged:
state directory, log prefix, options. **A declared lane switch** takes the
same rule (it runs the same provision with the same namer). **The
hostname** a lane switch reports stays its config name: it is sent from the
first pending inform, before the parent's record is read, and the
controller keeps the adoption inform's hostname for good; real UniFi
switches send none, and no UI or DNS name comes from it (CLAUDE.md §7), so
it was left.

**Tests.** `cmd/disunified/lane_naming_test.go` (the captured adopted
record: "USW Flex XG" named `device-1-cage26`; the driver's own form
replaced; an operator's name and an earlier given name kept; no parent
record, no name; without the default-name entry the test reads today's
"USW Flex XG" again) and `internal/drivers/breakout`'s
`TestParentMACAndCage`.

**Live (DX010, 2026-11-18 10:09-10:20 MST, package
`0.0.0+20261118.13d0650`).** At the bridge's start `dx010-cage3`, still
"USW Flex XG", was renamed by its provision (`device renamed=true`) to
`<parent>-cage3`, `0 of 5 ports changed`. Cage 26 split: started pending
10:12:28, asked for 10:12:44, CONNECTED 10:12:59, provision `device
renamed=true`; `stat/device` at 10:13:04 showed `<parent>-cage26`. Joined:
stopped 10:19:13 (4 collects over 4m15s), forgotten by the bridge (HTTP 200,
`rc ok`, no DeviceBusy 6 minutes after the adoption), state removed; port
26's override put back as found. **`arista-cage50`** takes its name at its
next start on a build with this: look for `provision: device renamed=true`
on its line and `<the Arista's UniFi name>-cage50` in `stat/device`.

### 16.15 The uplink is lit, and the lanes run 50G (2026-11-18)

**The asks.** Clint, 2026-11-18, of the DX010's cage-3 lane switch (a
breakout cable with no far ends): "The uplink port isn't lit", and "it
also probably should report 50g in the list of speeds as well".

**The uplink.** Port 5 was up only while a lane had link, so a lane switch
whose lanes have no far end showed five dark ports while online through
port 5. It is now up whenever the lane switch is attached to the split
cage and the parent has the cage enabled, at the cage's native speed,
full duplex, forwarding/root as before (`breakout.Snapshot`, `Uplink`).
What follows from it, decided:

- **Link changes.** The cable's `Health.LinkChanges` is its own: one rise
  while up, two per drop, the drops counted by the lane switch across
  collects (the cage disabled on the parent, a detach). Until now it was
  the lanes' drops together, so a lane's flaps were the uplink's too and
  could raise the link-flap alert on port 5 (`CLAUDE.md` §5: a rate of
  `link_down_count`). A lane's flaps stay on the lane's port.
- **Counters and FEC counters** are still the lanes' summed: the cable
  carries exactly the lanes' traffic.
- **Satisfaction.** Live, port 5 reads `satisfaction` 100 (reason 0),
  `link_down_count` 0, no anomaly, on both lane switches.
- **`Enabled`** is the cage's admin state on the parent (it was "any lane
  enabled"). **A cage disabled on the parent** takes the cable down too:
  every lane is held down there whatever the lane switch asks
  (`LaneView.CageDisabled`), so nothing passes the cable; the drop counts
  once (`TestUplinkFollowsTheCagesAdminState`). An unattached (pending)
  lane switch's cable is down: nothing of its push is written.
- **The two ends disagree, and that is left.** The parent still reports the
  cage's own port as the physical cage: down while no lane has link
  (`reportChildren` raises its speed to the native one only when a lane is
  up), and the controller's `downlink_table` entry for the child says
  speed 0. The controller's line to the lane switch comes from the child's
  own uplink: its record's `uplink` became `{up: true, speed: 100000,
  media: QSFP28, port_idx: 5}`, the device list's Uplink column "QSFP28
  (100 GbE)" where it showed "-", the device panel "Experience 100 GbE",
  and the Port Manager lists port 5 In Use, connected to the parent's port.
  Placement never needed the parent's port up (§6.6: placed on a down
  port), no save was refused, and lighting the parent's port would report
  a link the cage does not have.

**50G.** A lane claimed only the speeds it runs (on the DX010 1G, 10G, 25G
at 4x25G), so the drawer had no 50 GbE though the cage runs 2x50G. A claim
is something the bridge must then do: the controller validates a save
against `speed_caps`, and a pushed speed the bridge refuses leaves the UI
saying something false.

*Captured first* (Network 11.0.99, the DX010's empty cage 26 split and its
lane switch adopted; a test build that added 50G to the lanes' claims and
set their media, nothing else; every override restored after; records in
`local-information/lane-50g-20261118/`). `rest/device` saves of lane 1:

| Reported media (caps 1/10/25/50G) | accepted | `api.err.InvalidFecMode` |
|---|---|---|
| SFP28 | 50G, 25G and 10G without `fec_mode`; 25G with `rs-fec`, `fc-fec` or `disabled` | 50G and 10G with any `fec_mode` |
| QSFP28 | 50G, 25G and 10G without `fec_mode` | 50G, 25G and 10G with any `fec_mode` |

(40G and 100G, not claimed: `InvalidInterfaceSpeedDuplex` without a FEC,
`InvalidFecMode` with one.) The drawer, on an SFP28 lane claiming 50G:
the speed list is 50, 25, 10 and 1 GbE (with Auto unticked); **50 GbE shows
no FEC box and sends no `fec_mode`** (`{speed: 50000, autoneg: false,
full_duplex: true}`), and is saved; the push is `switch.port.1.speed=50000`,
`autoneg=disabled`, `duplex=enabled`, no FEC key. 25 GbE sends `fc-fec` and
is saved (`fec=cl-74`), as §10.3 of `sonic.md` found. So the report that
lets the drawer save both directions is **SFP28 for every lane, whatever
it runs**: as a QSFP28 (the 2x50G form until now), a 2x50G lane could take
50G but never be set back to 25G from the drawer, whose 25G save carries a
FEC.

*As built.* A lane of a lane switch claims the speeds it runs plus the
lane speeds of the cage's other split modes (`sonic` `laneClaims`: every
platform.json mode of more than one port; `arista-eos`: 25G and 50G where
the cage runs them), and reports SFP28. On the DX010 that is 1/10/25/50G
at 4x25G and 10/25/40/50G at 2x50G (a 2x50G lane's STATE_DB
`supported_speeds` is `20000,40000,50000`; 20G has no UniFi bit). The
uplink keeps claiming the cage's top speed only. A lane's forced speed
moves the cage between split modes (`sonic` `laneLayout`, `arista-eos`
`laneResplit`):

- forced 50G on a 4x25G lane: 2x50G; forced 25G or 10G on a 2x50G lane:
  4x25G[10G] (then the lane speed, 10G in the same batch); 1G, which no
  mode names but a 25G lane runs, to the split mode with the most ports
  (the lane speed waits a cycle for the new lanes' `supported_speeds`);
- lane speeds no one mode runs together (lane 1 50G, lane 2 25G) change
  nothing, one note; auto on every lane changes nothing (the module rule
  stays the parent's); a join stays the parent's port, as before;
- refused with a note: a lane in an aggregate or a mirror, a cage isolated
  or secured on the parent (MAC filter, 802.1X: the parent's plan rebuilds
  those, and a re-split without it would leave the new lanes outside the
  group or learning, fail open), a module that does not run the mode;
- on the 7160 the captured commands (`module-layout-20261117/`): `speed
  forced 50gfull` on /1 then /3, and `25gfull` on /1 and /3 back; 10G is
  not claimed there (every lane of a cage runs one speed);
- the parent's own forced speed of another split mode on a split cage with
  a lane switch writes nothing, with a note: between split modes the lane
  switch decides, else a forced 25G left on the cage would undo its 2x50G
  every cycle.

`internal/drivers/sonic/lanes.go`'s refusal ("a lane does not split or join its cage") is
narrowed to joins.

*The re-split is a breakout* (`breakoutTo`, the parent's own breakout path
cut out of `breakoutSpeed`): the YANG holds, the shapers, the IGMP rows,
the guard's counted rules, the static FDB entries and isolation leaving
first (`sonic.md` §11.38, §11.40), `PlanLayout`-style accounting. The new
lanes take the lane switch's push in the same batch, the slots the new
mode has (lanes 3-4 included on the way back: the lane switch now hands
the parent all four lane slots and the parent drops those the mode lacks);
the FEC follows a cycle later (§11.37). What the parent computes
switch-wide (LLDP-MED's TLVs, isolation, the MAC filter's entries) follows
at the parent's next reconcile: one `sonic apply (1 ports)` of TLVs live.
**Neither loop takes the re-split for new ports**: the parent counts each
lane switch's re-split (`laneLayouts`) and its next snapshot names the cage
in `Snapshot.LayoutWritten`, which the loop treats as a port its own push
wrote; the lane switch sees the count change in its view
(`LaneView.LaneLayouts`) and names every lane slot the same way. Until the
parent has read the switch again the lane plan writes nothing (its lanes
no longer match CONFIG_DB). **The lane switch stays attached and adopted**:
`CageLanes` reads 2 or 4, never 1 (the retire rule of §16.13 waits for 1),
and `SplitCages` keeps the cage (the adoption watcher sees no new split).

*Found live and fixed:* the empty slots of a 2x50G cage were seeded as free
slots (disabled, port security on) at the layout change, so the way back
brought lanes 3-4 up admin down. `devicemodel.Port.Reserved` marks a slot
the device brings back as the same port; the provision neither releases
nor disables its override (`unifiapi`, `TestSeedKeepsReservedSlots`).

*How the UI gets back from 2x50G.* Set the lane that holds the forced 50G
(lane 1 when it was set there) to 25 GbE in its drawer, which saves it with
FC-FEC: the cage goes to 4x25G. A 25G save on the other lane while lane 1
still holds 50G is the two-modes case: accepted by the controller,
written by nobody, noted (seen live).

**Tests.** `breakout`: `TestSnapshotFourLanes` (the dark lanes' cable up),
`TestUnattached` (down until attached), `TestUplinkFollowsTheCagesAdminState`,
`TestLaneResplit` (both ways through the parent, the wait for the parent's
read, the parent's own forced 25G refused, two modes). `sonic`:
`TestLanesFromTheSplitCapture`, `TestLaneSettings` (40G on a lane: no
mode). `arista-eos`: `TestLaneResplitBetweenSplitModes` over
`module-layout-20261117/` (split-by-rule to split-2x50 and back).
`informloop`: `TestReplayLaneSwitchSplitModes` replays the live run's five
pushes (`controller-11.0.99/replies-lane-switch-dx010-cage26-50g.ndjson`)
over the switch's capture of cage 26 split
(`sonic-igmp-202511.20261116-6c8eb1cf7/collect-cage26-4x25g.txt`, with that
image's `config --help`): each re-split one batch, no fresh ports, the
cycles after writing only the pushed FEC. `unifiapi`:
`TestSeedKeepsReservedSlots`.

**Live (DX010, 2026-11-18 21:28-22:35 MST, Network 11.0.99).** The REST
matrix and the drawer above on a test build (21:28-21:41). Then
`0.0.0+20261118.4665cdf`: both lane switches' uplinks up at 100G at the
first inform, `0 of 5 ports changed` each; 50 GbE saved from lane 1's
drawer, `sonic apply (cage 26 lanes, 4 changed)`: the IGMP rows out,
`config interface breakout -f -y Ethernet100 '2x50G'`, the two lanes up,
MTU, VLAN; the parent then `port layout changed as the controller's config
asked: [26(...)]`, the lane switch the same for port 2; no write in the
seven minutes after. A 25G drawer save on lane 2 beside lane 1's 50G: the
two-modes note. 25G on lane 1 from its drawer: 4x25G, lanes 3-4 admin down
(the free-slot seed, fixed in `bec743d`); on `bec743d` the same both ways
through REST, lanes 3-4 enabled, FC-FEC a cycle later, nothing after. Then
joined (port 26 forced 100G through REST, no `fec_mode`), retired and
forgotten by the bridge at 22:35 (4 collects over 4m0s, HTTP 200), state
removed, port 26's override put back as found. Cage 3's adopted lane
switch: its uplink up at 100G, its mode untouched.

### 16.16 A breakout cable's leg N is lane N (DX010 cage 20, settled 2026-11-25)

**Settled.** On 2026-11-25 at 18:32:41 MST the leg printed 1, read by the
operator at the far end (an access switch's port 49, LLDP on the lane),
linked as `Ethernet76` (lane 109, SONiC alias `Eth20/1`), the cage's first
child: the lane switch's port 1. SONiC's child order is the leg order on
cage 20, and the driver's lane order (SONiC's) was right all along.

**How it went wrong for a day.** A report on 2026-11-24 ("1 is plugged in
right now, but it says port 4 on the virtual switch is lit") was checked
three times. A first pass concluded "not reversed" by assuming which far
end held leg 1. A second pass took the report as the observation, matched
it to syslog (`Ethernet79` up 16:48:53, down 16:54:55, while a leg was in
another switch), and built and deployed a per-cage reversal (2ea394a,
on the switch from 2026-11-24 17:54). The operator then doubted his own
recollection, and the plug-in test above, with the label read at the
moment the link came up, put leg 1 on `Ethernet76`: the reversal was
reverted. Syslog only says which interface came up when; which leg it was
is only as good as the reading of the label at that moment. The test that
settles a leg: one leg plugged in alone, its printed number read at that
moment, `show interfaces status` on the switch.

**What the platform files cannot say.** `port_config.ini` and
`platform.json` list each cage's serdes lanes ascending and name the
children `Eth<cage>/1..4` in that order; the Broadcom config's per-core
`xgxs_tx_lane_map` / `xgxs_rx_lane_map` and polarity flips differ on every
core. Whether logical lane 0 is the module's lane 1 is the board's wiring,
and a 100G link cannot reveal it (100GBASE-R's PCS reorders its lanes).
Only a plug-in test can. Test: `internal/drivers/sonic/lanes_cage20_test.go`
against the switch read on 2026-11-24
(`sonic-igmp-202511.20261116-6c8eb1cf7/collect-cage20-legs.txt`).

**Still unobserved:** legs 2-4 of cage 20 (one leg in alone, its label
read, the interface that comes up); cages 3 and 22 (leg 1 alone:
`Ethernet8` / `Ethernet84` expected); the Arista parent (leg 1 alone into
the 7160's split test cage).

**The UI draws a `USFXG` in index order:** port 1 alone at the left, ports
2-4, then port 5. Since §16.17 port 1 is the cable and leg N is port N+1.

### 16.17 The cable is port 1 (both parents, deployed 2026-11-25)

**The request.** Clint, with the cage 20 lane switch's picture on screen:
"the uplink to switch port shouldn't be the last one. it should be the
left most one" -- the lone tile at the left of the Flex XG's picture,
which is port 1 (it carried the aggregate's mark). Until then the lanes
were ports 1-4 and the cable port 5, the real Flex XG's uplink index
(`docs/breakout-lag.md` §6.6).

**As built (fa3bf0c).** The breakout driver presents the cable as port 1
and lane N (the parents' numbering, the cable's leg N) as port N+1; the
parents keep numbering lanes 1..N, and `portOf`/`laneOf` in
`internal/drivers/breakout/breakout.go` are the one mapping (the push's
ports, `PlanPorts`' answer, mirror sources, MACs, aliases, a re-split's
written slots). The lane switch's uplink is fixed to the cable
(`Snapshot.UplinkFixed`): `UplinkPort()` had preferred any port with a
bridge LLDP neighbour, so a lane facing another switch took the uplink
mark and the controller placed the lane switch under that switch (cage
20 under `access`, 2026-11-24). The controller took a USFXG with its
uplink on port 1 without a complaint: the record shows port 1 `is_uplink`,
100 GbE, and the lane switch under its parent's cage. The recorded
lane-switch pushes are replayed through `lanePorts`
(`internal/informloop/lane_layout_test.go`), which renumbers them as the
controller does once the overrides have moved.

**The deploy, and what to do differently next time.** On each parent:
stop the bridge, move each lane switch's `port_overrides` through `PUT
rest/device/<id>` (port 5 -> 1, N -> N+1, `aggregate_members` with them),
install, start. On the DX010 the lane switches' `layout.json` were also
set aside (`layout.json.pre-uplink1-20261125`) so that the moved config,
which changed cage 20's aggregate, would not be withheld as fresh ports.
What went wrong: **at the start each lane switch re-applied the push
stored in its `device.json`, still in the old numbering, before the
controller's next push**. On the DX010 that took Ethernet78/79 out of
PortChannel2001 and wrote shifted descriptions for about 30 s until the
new push put it right. On the Arista it wrote `Ethernet50/2` on lane 1 and
so on; the naming step read those descriptions back into the controller
and the next push kept them, until the names were put back through the
API (`Ethernet50/1..4` on ports 2-5). A renumbering deploy must keep the
stored push from being reconciled under the new numbers (renumber it in
`device.json`, or clear it while the bridge is stopped so the controller's
next push is the first), and check the port names in the controller after.
Since 2026-12-03 the loop does the first part itself (§16.20).
End state, both parents: the cable on port 1 with the uplink mark, leg N
on port N+1, the controller's names `Eth20/N`, `Eth22/N`, `Ethernet50/N`
on ports N+1, no lane descriptions; cage 20's aggregate on ports 2-4
(`PortChannel2001` = Ethernet76-78) and the trunk on port 5 (Ethernet79).

### 16.18 Split and join by what is in the cage (DX010, built 2026-11-25)

**Why.** Clint, 2026-11-25: "I thought we had splitting the cage
automatically when a breakout dac was inserted. I also thought we had
automatic deletion, but cage 22 is empty and has no dac". Both existed,
for narrower cases than he expected. The split of §16.2 ran only for a
module whose compliance code runs split layouts alone (`CA-25G-S`,
`CA-25G-N`, `4x10GBASE-SR`); a breakout AOC or a CR4-coded breakout DAC
carries the same code as a straight cable, so the cage stayed whole
(cage 16, a 1x4 AOC with one leg in a NIC). The retirement of §16.13 ran
when the cage became whole again; unplugging a breakout leaves the cage
split and empty, so nothing happened (cage 22). Clint: "Build both".

**The cable does say it: SFF-8636 byte 113.** A first build went by
light (split a cage lit on some lanes only); Clint: "by light? This is
crazy, the dac should report what modes it supports". It does. Byte 113
of lower page 0, bits 6-4, is the far-end implementation: `100` = four far
ends of one channel each (a 1x4 breakout), `101` = two far ends of two
channels, `001` = one far end of four channels (a straight cable), `000`
unspecified. Read on the DX010 on 2026-11-25: the 1x4 AOC in cage 16 and
the breakout DAC in cage 20 `0x40`, the straight DACs of the uplink
(cages 31, 32) `0x10`, every other module `0x00`. xcvrd does not store
the byte and `sfputil show eeprom` does not print it; `sfputil show
eeprom-hexdump -p <port> -n 0` does (the driver keeps only the first two
bytes of the 0x70 line: bytes 123-126 on it are the module's
password-entry area). The light build was replaced before it split
anything.

**The rules (`internal/drivers/sonic/auto_layout.go`), on Auto only, as
the driver's own writes (never in the first-push hold's plan):**

- **Split:** a whole cage with no link whose module's byte 113 says four
  far ends (or two of two channels) is broken out to the platform mode
  with that many ports, at once. Byte 113 is read once per module (by its
  serial) in the driver's sfputil read, in the same pass as the EEPROM of
  a module xcvrd has not read; a failed read is asked again at that
  read's pace, not every collect. A module that leaves the byte `0x00`
  keeps the rule of §16.2.
- **Join:** a split cage, no link, no module record, and `sfputil show
  presence` saying its cage is empty for `emptyHold` (5 min), is joined
  to its whole mode; the cage then retires its lane switch (§16.13).
  Without a presence reading nothing is joined.

**Tests:** `auto_layout_test.go` against the switch read on 2026-11-25
20:40 (`collect-farend.txt`, `sfp-read-farend.txt`): byte 113 per module,
cage 16 split to 4x25G and nothing else, none under a forced speed or in
the controller-only plan, the byte read once per module, cage 20 (split,
a module) never joined, no join without a presence reading, and the
join's plan (cage 20 marked due: its lane aggregate dissolved first, then
`1x100G[40G]`). No capture holds a split cage left empty: cage 22 was
joined by the controller at 20:00:44, before it could be read so. The
join decision is checked live at the next unplug of a breakout.

**The Arista parent: the split, by EOS's own decode (2026-11-25).** EOS
4.26.14M decodes byte 113 in `show interfaces transceiver eeprom` (the
command the module rule already reads): `"Far end implementation"` with
`"Num ends"` and `"Num channels per end"` (4 and 1 on cage 50's CA-25G-S
breakout DAC; 0 and 0, unspecified, on the CWDM4 and the CA-25G-L DAC);
`show idprom transceiver EthernetN extended` shows the raw byte (`0x40`).
`layout.go` `farEndSpeed`: a whole, unlinked cage on Auto whose cable
says four far ends of one channel (or two of two) is split by `speed
forced 25gfull` (`50gfull`) on lane 1, refused for an aggregate or a mirror
as the module rule is. Tests: `far_end_test.go` (`far-end-20261125/`, and
the 2026-11-17 joined state with that read of the same cable). The empty
join is SONiC's only: EOS keeps a split cage's lanes when the module goes,
and the Arista parent has no presence read yet (the register).

**FEC on an AOC's lanes.** This AOC's code is 01h (BER 5e-5): the
standard wants RS on its lanes, which a 25G lane here cannot run
(`docs/fec-by-standard.md` §5), so the module rule writes no FEC and says
why; the far end must be set to the lane's FEC (FC or none) by hand.

### 16.19 A lane does not announce its parent (both parents, built 2026-11-28)

**What happened (DX010, 2026-11-25, Network 11.0.99).** Cage 20's leg 4
sat in the gateway's SFP28 1 (its port 11) for ten minutes, 19:03:48 to
19:13:53, on its way to `access`. The controller moved the DX010's uplink
from the gateway's port 15 (the DX010's aggregate) to port 11; once the leg
was pulled, the DX010's record read `state 0`, `disconnection_reason:
PORT_DOWN, uplink <gateway>, port '11'`, and so it stayed, while every
inform was answered HTTP 200 and the next one marked it connected and
disconnected in the same second. Forwarding was untouched, and a config
change still reached the switch: a port override saved at 20:00:30 was
applied at 20:01:01. That save's provision is also when the record came
back, on port 15 with `uplink_source: lldp_uplink` (seen once, cause not
proven). Restarting the switch's lldp container at 19:45, so that the
gateway saw the DX010 afresh on 15 and 19, did not move it.

**Why.** lldpd sends one chassis id on every interface (eth0's MAC, the
switch's own; EOS does the same), so a lane announced the parent itself:
`Eth20/4` with the DX010's chassis id. The gateway listed the DX010 as its
neighbour on port 11 beside 15 and 19, and the controller took port 11
(`docs/topology-placement.md` §2: an upstream switch's report places a
device, and the placement outlives the report). The DX010's own report
named the right local port (31) throughout; the controller paired it with
the gateway's port 11.

**The fix: the parent's lanes only receive.** On a split cage with a lane
switch attached, every lane's LLDP transmit is off; everywhere else it is
the default, so a lane handed back (a detach, a join) sends again. The
lanes keep receiving, so their neighbours still reach the lane switch's
report. It is the driver's own write: never in `PlanPorts` (the first-push
hold), counted in the apply as the module's FEC is.

- **sonic** (`lldp_tx.go`): `docker exec lldp lldpcli configure ports
  <lane> lldp status rx-only` (`rx-and-tx` back), read from lldpcli's JSON
  `status` (`collect.py` `lldp_status`; lldpd 1.0.16 on the image). lldpd
  forgets it on an lldp container restart and for an interface a breakout
  makes; the read shows that and the next reconcile writes it again.
  lldpmgrd never touches it (it sets only the port id and description).
  Capture: `sonic-igmp-202511.20261116-6c8eb1cf7/collect-lldp-rx-only.txt`
  (the empty cage 6 set rx-only by hand for the read).
- **arista-eos** (`lldp_tx.go`): `no lldp transmit` on each lane (`lldp
  transmit` takes the line out), read back from the running config as that
  line; `show lldp` then lists the lane `txEnabled: false`. Not in a batch
  that changes the cage's lane count. Capture:
  `arista-eos-4.26.14M/lldp-transmit-20261128/` (the empty test cage's
  lane 1).

**What it costs.** A host or switch on a lane no longer sees an LLDP
neighbour on that port (aggregation and access switches on cage 20's
lanes showed the DX010 there). Making the lane switch announce itself on
its lanes, with its own chassis id, as a real Flex XG would, gives that
back. lldpd and EOS both have one chassis id per system, so those frames
would come from the bridge, and the bridge needs `CAP_NET_RAW` on SONiC,
where it runs as `admin`. Not built: whether the controller would then
place the lane switch on a lane's far end instead of its cage is not
captured.

**Seen live 2026-11-29** (Network 11.0.99). On the Arista the first cycle
after the restart wrote `no lldp transmit` on the four lanes of its one
attached cage, and `show lldp` read `Tx Enabled No` for them. On the DX010
it wrote `rx-only` on the eight lanes of its two attached cages, and
`lldpcli` read `RX only` there. The lanes' TX counters stopped. Every
later cycle on both switches wrote nothing. The UniFi switches on the
cabled lanes (three lanes on one switch, one on another) dropped the
DX010 from their `lldp_table` within about two and five minutes of the
write. That is the 120 s TTL plus each switch's next inform. Both
parents, all three lane switches and the neighbours stayed connected, and
the DX010 kept its uplink on its real port. The trap itself (a lane
cabled into an upstream switch, then pulled) has not been replayed.

### 16.20 The stored push is held from a renumbered port (both parents, built 2026-12-03)

**The fault (§16.17).** A start reconciles the push stored in `device.json`
before the controller's next push: a device that lost its config while the
bridge was down gets it back (CLAUDE.md §3). After the build that made the
cable port 1, that push was still in the old numbering, and the first
reconcile wrote it onto the new ports: on the DX010 two lanes left
`PortChannel2001` and the lanes took shifted descriptions; on the Arista
the naming step then read those descriptions into the controller's port
names. The fresh-port baseline (`layout.json`, CLAUDE.md §1) did not stop
it: that comparison runs at the first collect, after the start's reconcile,
and on the DX010 `layout.json` had been set aside so that the moved
overrides would not be withheld.

**What the loop does now** (`internal/informloop/stored.go`).

- Every apply and every reconcile of a push records the layout it ran
  under: each port's identity (`portIdentities`: the interface name and the
  interfaces behind it), in `device.json` as `applied_layout`, written only
  when it changes. A `setdefault` drops it with the push.
- At the start the loop compares the startup snapshot with that record. A
  state file written before this build has none; the previous run's
  `layout.json` ports stand in for it, since every reconcile of that run
  applied the push under them. With neither there is nothing to compare,
  and the start behaves as before.
- A port whose identity differs is held from the stored push: the push's
  config for it was written for another occupant. In a renumbering every
  port differs (the cable's identity has no lanes behind it, so it differs
  from lane 1's at port 1). A push that was still pending in `device.json`
  at the start (received, not yet applied) is held the same way; a push
  with any other cfgversion is the controller's next one.
- The hold ends for every port when the controller's next push is applied,
  through the usual path: the first-push hold (only before any push was
  applied, so never here) and the fresh-port withholding apply to it as to
  any push. It ends for one port when that port's identity is back to the
  recorded one. While a port is held, the record keeps its old identity, so
  a restart before the next push holds it again.
- Only the port writes are held. The push's VLANs, address, NTP, syslog,
  SSH keys and the other device-wide settings do not depend on a port's
  number and are applied as before. A power device's outlets are not
  covered: no driver renumbers them.
- Without a `Planner` the held ports are still left out: the push was
  written for another occupant whether or not it would change anything
  (fail closed).

**Where this departs from the register's proposal**, which held the whole
stored push while the layout differed: the hold is per port. A Proxmox
guest that moved while its node's bridge was stopped would otherwise stop
the reconcile of every other port on that node until a push that may not
come for days (the controller pushes only when its config changes). Per
port, the held set is the ports whose occupant changed, which in a
renumbering is all of them.

**The naming step cannot copy a description the bridge wrote from the
stored push.** A lane's description comes only from a push's name for that
port (`desiredPorts`: a name that is not one of the port's defaults), and
held ports get no write from the stored push. A description already on a
lane was written under its own lane's controller name, whatever the number,
so the naming step moves that name with the lane. The provision code is
unchanged. The exception is a device that a build without this change has
already written over, as on 2026-11-25: its names are put back by hand.

**Tests** (`internal/informloop/replay_lane_renumber_test.go`), on real
captures. The build before fa3bf0c reported the same ports at other indexes
(that commit changed `portOf` alone), so its layout is the current one
renumbered back (`preRenumberLayout`, the inverse of `lanePorts`).

- `TestReplayLaneRenumberHoldsStoredPush`, sonic: cage 3 of the DX010
  (`collect-split-dac.txt`) with the controller's seeded push as recorded
  on 2026-11-16 (`Eth3/N` on port N, the cable `Eth3` on port 5), and the
  state as the Arista's lane switch had it: an older `device.json`, with
  `layout.json` kept. The start writes nothing to a lane, each lane's name
  is still one of its defaults, and a later recorded push (renumbered, as
  the controller sent it once the overrides had moved) is applied and ends
  the hold.
- `TestReplayAristaLaneRenumberHoldsStoredAggregate`, arista-eos: cage 54
  with the Flex XG aggregate push in the old numbering, the state as the
  DX010's lane switches would have had it with this build
  (`applied_layout` in `device.json`, `layout.json` set aside). The start
  writes nothing. The renumbered push then writes the batch of §7b
  (`aristaFlexXGBatch`), and a restart with the record written holds
  nothing and writes nothing.
- `TestReplayLaneUnchangedLayoutAppliesStoredPush`, sonic cage 2: with the
  layout unchanged, a start still writes the stored aggregate to lanes
  that lack it.
- `internal/device`: the record persists, is never kept without a push, and
  goes with a Forget.

On `main` (d70686e) the first two fail as the live run did: the sonic start
writes `description 'Eth3/2'` on `Ethernet8` (lane 1), and every lane's name
would go to the controller shifted by one. The Arista start writes channel
group 1541 on `Ethernet54/1-3`, and the controller's push then has to move
it. The third passes on `main` too.

**A renumbering deploy, from now on.** Move the overrides through the API
with the bridge stopped, as before; the stored push no longer needs
clearing. `layout.json` still decides the fresh-port withholding. Kept,
every renumbered port is fresh, and the controller's next push is withheld
from a port it would change until it matches. Set aside, that push goes
through, and the stored push is still held through `applied_layout`. A
state file written before this build has no `applied_layout`, so that
build's first start is protected only while `layout.json` is kept.

**Not covered.** The hold lasts until the controller pushes: a renumbering
whose overrides were not moved gets no push, and its ports get no
reconcile until a save in the UI or a force-provision. A stop in the one
inform interval between a controller-asked split and the next reconcile
leaves the record a split behind, and that cage's port is held from the
stored push until the next push.

**Not run live.** Nothing ran on a device or the controller: the change
is proven by the replays above, built from committed captures.
