# Arista side: EOS 4.26.14M on a DCS-7160-48TC6-F

Captured and verified against Clint's switch on 2026-09-19/20. **Everything here was run
against the real device.** Raw command output lives in
[`docs/fixtures/arista-eos-4.26.14M/`](../fixtures/arista-eos-4.26.14M), scrubbed by [`scripts/sanitize-arista-eos.py`](../../scripts/sanitize-arista-eos.py) (MACs, IPs, serials,
hostnames and descriptions rewritten; structure and types untouched).

## 1. The version is pinned for good

- EOS **4.26.14M**, i686, hardware revision 11.00. Confirmed live via `show version`.
- **4.26 is the last train that supports the 7160 series.** Arista's end-of-support notice
  states that EOS 4.27 and later will not support the DCS-7160 models
  (<https://www.arista.com/en/support/advisories-notices/end-of-support/17443-end-of-software-support-for-7160-series>).
  So the output schemas in the fixtures are the schemas this switch will have forever. Write
  the collector against the fixtures, not against current Arista docs.
- No PoE: `show poe` is `% Invalid input`. Drop it from the poll list; report `port_poe: false`.
- Two commands from the plan were renamed on this train: `show environment temperature` and
  `show environment cooling` are deprecated in favour of `show system environment temperature`
  / `show system environment cooling` (the old names error out).

## 2. Transports

The driver speaks two transports; both run the same command list and parse
the same JSON, and every batch is prefixed with `enable` because eAPI and a
fresh SSH session start at privilege 1 whatever the user's level (`show
interfaces flow-control` refuses to run there). The account must therefore
reach enable mode **without an enable password**; writes also need config
mode and end with `write memory`.

- **eAPI** (`url: https://<switch>/command-api`, `username_env` +
  `password_env`): JSON-RPC 2.0, method `runCmds`, HTTP basic auth, TLS
  1.2 with RSA key exchange (EOS 4.26 refuses ECDHE). This is the primary
  transport and the only one that can run text-format commands, which is
  where the FEC codeword counters come from (`show interfaces <lane> phy
  detail`): over SSH they stay unset and the satisfaction score counts
  frame errors only. eAPI has
  to be enabled on the switch first (one config block, in enable mode):

  ```
  configure
  management api http-commands
     no shutdown
  end
  write memory
  ```

  Once it is up, `https://<switch>/explorer.html` is the **Command API
  Explorer**: the exact JSON schema of every show command *for the running
  EOS version*, the authoritative reference for 4.26.14M.
- **SSH** (`ssh: user@switch`): key authentication only (ssh-agent, then
  `~/.ssh/id_ed25519` / `id_rsa`, or `options.ssh_key`), host key checked
  against `known_hosts` (`options.known_hosts`; loading it is mandatory),
  no password support. Commands are sent in one session with `| json`
  appended; any `% ...` line fails the batch. Needs nothing enabled on the
  switch. The fixtures were captured this way.

- **eAPI over the unix socket** (`options.transport: local`), for a bridge
  that runs on the switch itself: `protocol unix-socket`,
  `/var/run/command-api.sock`, no authentication, the same replies as
  HTTPS. Built and tried on 4.26.14M 2026-11-18; the write-up, what is
  verified and what is not are in
  [`arista-on-switch.md`](arista-on-switch.md).

## 3. Prior art for the API

| Project | Relevance | Verdict |
|---|---|---|
| [aristanetworks/goeapi](https://github.com/aristanetworks/goeapi) — official Go client, BSD-3 | JSON-RPC transport, INI profiles, typed `module/` structs for `show version`, `show interfaces switchport`, system | **Stale**: last release v1.0.0 (2022-07-26), "Go 1.5+", best-effort support. The typed modules cover almost none of what we need. Use it, at most, as a reference for the JSON-RPC envelope; a hand-written client is ~60 lines. |
| [enix/arista-eapi-exporter](https://github.com/enix/arista-eapi-exporter) — Prometheus exporter, Python, MIT | Polls `show version`, `show interfaces`, `show hardware capacity` etc. via eAPI, YAML-driven command list, supports HTTPS-insecure and unix socket | Good operational reference for a polling loop; reads `memFree`/`memTotal`/`uptime` from `show version` and `bandwidth`/`description` from `show interfaces` — same fields we map. |
| [arista-eosplus/pyeapi](https://github.com/arista-eosplus/pyeapi) — official Python client | `api/interfaces.py` etc. parse the same JSON; useful to see which keys Arista themselves consider stable | Reference only (bridge is Go). |
| [ansible-collections/arista.eos](https://github.com/ansible-collections/arista.eos) `eos_eapi` module | Shows the exact config lines to enable eAPI/unix-socket and the `show management api http-commands` state model | Reference for §2. |
| [eos-eapi](https://docs.rs/eos-eapi/latest/eos_eapi/) Rust crate | Minimal JSON-RPC client; confirms how small a client needs to be | Reference only. |

eAPI itself is JSON-RPC 2.0, method `runCmds`, params `{version: 1, cmds: [...], format: "json"}`,
POST to `/command-api` with HTTP basic auth. This envelope has not changed since EOS 4.12, so
version-specific concerns are entirely in the per-command output, which is what the fixtures pin.

## 4. Command → UniFi field mapping (from the fixtures)

What the driver runs, all present in [`docs/fixtures/arista-eos-4.26.14M/`](../fixtures/arista-eos-4.26.14M):

- **At startup, and again every 30 polls** (the media map and hardware
  table): `show version`, `show hostname`, `show interfaces status`,
  `show inventory`, `show interfaces transceiver properties`,
  `show interfaces hardware`, `show lldp local-info`.
- **Every poll**: `show version`, `show interfaces`, `show lldp neighbors
  detail`, `show spanning-tree`, `show processes top once`, `show system
  environment temperature`, `show mac address-table`, `show interfaces
  transceiver`, `show interfaces error-correction`, `show interfaces
  flow-control`, `show port-channel summary`, `show system environment
  cooling`, `show system environment power`, `show interfaces switchport`,
  `show vlan`, `show storm-control`, `show ip igmp snooping`, `show
  running-config`, `show interfaces status errdisabled`, `show spanning-tree
  root detail`, `show interfaces transceiver dom thresholds`, `show
  spanning-tree topology status detail`, `show ip arp`, `show hardware
  capacity`.
- **Every poll, text, eAPI only**: `show interfaces <lane> phy detail` for
  each up lane (FEC counters).

`Start` runs the startup set and one full poll, so a missing command or a
bad credential fails immediately. The core mappings:

### `port_table` from `show interfaces` → `interfaces["EthernetN"]`

| UniFi field | EOS source | Notes |
|---|---|---|
| `port_idx` | parsed from `name` | `Ethernet1`..`Ethernet48` → 1..48; `Ethernet49/1`..`Ethernet54/1` → 49..54 |
| `ifname`, `name` | `name`, `description` | description is empty on all ports today |
| `up` | `interfaceStatus == "connected"` | enum seen: `connected`, `notconnect`; `disabled`/`errdisabled` exist on EOS but not in the capture |
| `enable` | `interfaceStatus != "disabled"` | |
| `speed` (Mbps) | `bandwidth / 1_000_000` | 100G ports report `100000000000`; down ports report `0` in `show interfaces status` but the configured value in `show interfaces` |
| `full_duplex` | `duplex == "duplexFull"` | |
| `mtu` | `mtu` | 9214 on the QSFP ports |
| `media` | `interfaceType` from `show interfaces status` | seen: `10GBASE-T` (×48), `100GBASE-CR4`, `100GBASE-CWDM4`, `Not Present`, `N/A` (breakout lanes) |
| `rx_bytes`, `tx_bytes` | `interfaceCounters.inOctets`, `.outOctets` | |
| `rx_packets`, `tx_packets` | `inUcastPkts+inMulticastPkts+inBroadcastPkts` (or `inTotalPkts`), same for out | |
| `rx_errors`, `tx_errors` | `interfaceCounters.totalInErrors`, `.totalOutErrors` | `inputErrorsDetail`/`outputErrorsDetail` break them down |
| `rx_dropped`, `tx_dropped` | `interfaceCounters.inDiscards`, `.outDiscards` | |
| `stp_state` | `show spanning-tree` → `spanningTreeInstances.MST0.interfaces[name].state` | `forwarding` etc.; only ports participating in STP appear (3 of 62) — default the rest to `disabled` |
| `port_poe`, `poe_*` | — | always false / absent, no PoE hardware |
| `is_uplink` | LLDP neighbour that is a UniFi device on `Ethernet49/1` | or simply the port facing the upstream aggregation switch |

### Breakout ports need a rule

`Ethernet50` is configured as 4×25G breakout, so `show interfaces` lists `Ethernet50/1..50/4`,
while every other QSFP slot is a single `EthernetNN/1`. `Ethernet52/1` reports
`interfaceType: "Not Present"` (no optic). The controller-side profile (UDC48X6) has one
QSFP28 port per slot, so the collector must **fold lanes into their parent slot**: port 50 is
"up" if any lane is up, counters summed. Also present: `Management1`, the OOB port, reported
as `System.OOBInterfaces` (link state, address) for the loop's in-band warning; and
`Vlan*` (and, until 2026-11-15, `Port-Channel1..4`, defined with no members: leftovers
of emptied aggregates, removed; §4, Aggregates).

### `lldp_table` from `show lldp neighbors` → `lldpNeighbors[]`

`{port, neighborDevice, neighborPort, ttl}` per entry; `show lldp neighbors detail` adds the
chassis ID (MAC), management address, system description and capabilities for the UniFi
`lldp_table` `chassis_id`/`port_id` fields.

### `sys_stats`

- `cpu`: `100 - cpuInfo["%Cpu(s)"].idle` from `show processes top once`
- `mem_total`, `mem_used`, `mem_buffer`: `memInfo.physicalMem` (kB) from the same command, or
  `memTotal`/`memFree` from `show version`
- `uptime`: `show version` → `uptime` (seconds, float)
- optional temperature: `show system environment temperature` (`cardSlots[].tempSensors[]`)
- optics: `show interfaces transceiver` gives `rxPower`/`txPower`/`temperature` per port —
  UniFi's SFP detail view reads `sfp_*` fields; worth wiring in phase 0.5

### Health signals, all verified on 4.26.14M

These fill `Port.Health`, which goes out as raw port fields
(`link_down_count`, `stp_state_change_count`, `sfp_rxfault`/`sfp_txfault`)
and the satisfaction score, never as `anomalies` bits (`docs/feature-map.md`
§2: that field is what a switch detected, and the controller raises an alert
per bit; it derives its own link-flap and SFP alerts from the raw fields).

- `show interfaces` → `interfaceCounters.linkStatusChanges` (link flaps),
  every transition up or down since `interfaceCounters.lastClear`. The
  driver turns it into drops (`linkDrops`, since 2026-11-15) and reports
  `Health.LinkChanges` as the transitions of a link that started down
  (`2*drops`, `+1` while up), so the halved `link_down_count` is exact:
  - counted from boot (`lastClear` within 60 s of `show version`'s
    `bootupTimestamp`; 0.48 s in the 2026-09-19 capture), EOS counts one
    transition per interface at the start: every never-up port reads 1,
    a port up once 2 (read 2026-11-14), Ethernet49/1's 18 are 8 drops.
    Drops = `(n-1)/2`. The halved count was one too many on an up port
    until then;
  - counted from a `clear counters` (live 2026-11-15: 0 on every
    interface, up or down, 14 h after one), the count starts at 0 from the
    link's state then: drops = `ceil(n/2)` down, `floor(n/2)` up.
  A cage's drops are its lanes' added (the lanes' transitions summed would
  count each up lane's rise). `clear counters` lowers the count, as it
  lowers every counter; a fall raises nothing at the controller. An admin
  shutdown of a port with no link counts nothing (live 2026-11-15,
  Ethernet2 in a commit-timer session, aborted:
  `docs/fixtures/arista-eos-4.26.14M/link-counters/`).
- `show spanning-tree topology status detail` → `topologies.Cist.interfaces[].numChanges`,
  the interface's STP state changes (3 for one link-up), sent as
  `stp_state_change_count`, the field the controller's STP-flap alert
  carries (`docs/feature-map.md` §2). **EOS keeps it per link-up**: a down
  interface is not listed (read 2026-11-14, and 2026-11-15 for Ethernet2
  and Ethernet54/1), and a link that comes back starts from nothing
  (Ethernet49/1 in the 2026-09-19 capture: 9 rises since boot, 3 changes;
  Ethernet1 at 3 after its one rise, live 2026-11-15). Raw, the count fell
  to 0 with every drop and came back whole with the next link-up, which
  between two informs reads as every change of a link-up at once: the
  STP-flap alert is a rate (`CLAUDE.md` §5). So the driver holds it per
  interface across collects (`holdSTPChanges`, since 2026-11-15): growth
  within a link-up adds its growth, a new link-up (the count fell, or the
  interface's drops grew since the last collect) adds its whole count, a
  down interface keeps its total, and a lane no longer there (a joined
  cage) still counts towards its cage. The count never falls while the
  bridge runs; a bridge restart starts again from EOS's counts (one fall).
  It is held in the driver, not in `internal/device`, because the shape is
  EOS's: a generic hold there would also hide a real reset on the other
  drivers (`sonic`'s l2d count and mstpd's on `proxmox` are per bridge
  port, kept while the link is down). **Not seen live:** the 7160 has no
  MAC loopback (`traffic-loopback source system device mac|phy`:
  "Unavailable command (not supported on this hardware platform)",
  2026-11-15) and the test ports have no link, so no interface went down
  and came back in STP during the capture; the per-link-up rule rests on
  the two captures above. `TestSTPChangesHeldAcrossLinkUps` drives the
  hold through them.
  (`show spanning-tree`'s `interfaces[].inconsistentFeatures` names the
  guards holding a port; no port field carries it, so it is not read.)
- `show storm-control` → `interfaces[<lane>].trafficTypes.{broadcast,multicast,unknown-unicast}.drop`
  → `StormDropsBroadcast` / `StormDropsMulticast` / `StormDropsUnicast` (a split
  cage adds its lanes), which `internal/device` turns into the `anomalies`
  storm bits 1/2/4 when a count grows between informs. The same command
  already gives the configured levels. Captured with all three types set
  on a test port (`docs/fixtures/arista-eos-4.26.14M/storm-control-all-types/`,
  JSON and the CLI's table, whose `Drops` column is the same number); an
  interface without storm control is absent. Arista's
  `ARISTA-STORM-CONTROL-MIB` defines the count, `aristaStormControlIfDrops`,
  as a Counter64 per interface and traffic class ("packets dropped ... as a
  result of this entry's storm control threshold level"), i.e. cumulative.
  4.26.14M has no `clear storm-control` (the CLI answers `% Unrecognized
  command`), and neither `clear counters Ethernet1` nor `clear counters`
  resets the count (it read 2748 after both, 2026-11-14); removing the
  interface's storm control removes its entry. Whether a link flap resets
  it is not known -- a count that goes down sets nothing. The count shows
  up a few seconds after the frames: a read right after a 3-second burst
  said 0. **Seen above 0 on 2026-11-14** (§9.8): an unknown-unicast storm
  caught on the uplink (`storm-control-drops/`, `drop` 2230), and the
  deployed bridge's next inform raised the controller's "Unicast Storm
  Detected" alert for that port.
- **Optic fault flags (`sfp_rxfault` / `sfp_txfault`, 2026-11-15).** On a
  UniFi switch they are the module's own loss of receive signal and transmit
  fault, sent only with a module seated, never the link and never a DOM
  threshold. The SONiC driver established it on the ECS
  ([`sonic.md`](sonic.md) §10.10), and the site's 41 real devices agree on
  Network 11.0.99 (`stat/device`, read 2026-11-15): every `sfp_rxfault` true
  is on a down port whose optic reads no light (`sfp_rxpower` `0.00`, or
  `-40.00` on the US-16-XG), on the ECS, the USW Aggregation and the
  US-16-XG alike; a down port that still receives light (the ECS's port
  16, -1.52 dBm) has none; no lit port is faulted; `sfp_txfault` is false
  everywhere; and **no inform carries a threshold**, so the controller
  cannot compare one either. The site's UniFi gateway reports the same pair
  as `sfp_rx_los` / `sfp_tx_fault`. Whether a lit reading beyond its
  warning or alarm threshold faults a UniFi switch's port is **not
  captured**: no real port on the site has such a reading.

  **What EOS 4.26.14M gives** (`docs/fixtures/arista-eos-4.26.14M/optic-flags/`,
  read 2026-11-15 with a 100GBASE-CWDM4 seated in cage 49 with no fibre, a
  100G DAC linked in cage 53, cage 54 empty; the 2026-09-19 capture is the
  same CWDM4 linked, with light):

  | Command | Module flags? |
  |---|---|
  | `show interfaces X phy detail` (text) | **yes**: `RX_LOS since system boot` and `TX_FAULT since system boot`, Current State `True`/`False`, then a change count and the last change. Dark CWDM4: RX_LOS `True` (1 change, when it was seated), TX_FAULT `False`; the same module lit (2026-09-19): `False`/`False`, 6 changes; DAC and empty cage: `False`/`False`. Per interface: the inactive Et49/2 of the unsplit cage also reads `True` |
  | `... phy detail \| json` | only `phyStatuses[].text`, the same text in a string |
  | `show interfaces transceiver` / `dom` / `dom thresholds` / `detail` | readings and thresholds only (`dom` and `dom thresholds` print the dark module's aggregate RX power as `-Infinity`, `finiteJSON`) |
  | `show interfaces transceiver hardware` / `properties` | media type, power, wavelength |
  | `show interfaces transceiver eeprom` | the decoded static pages (identifier, compliance, the options that say `TX_FAULT implemented`), no status bytes |
  | `show interfaces transceiver channels` | `This is an unconverted command` (JSON); empty text |
  | `show interfaces transceiver performance-monitoring` | empty |
  | `show idprom transceiver X` | a hex dump of page 00h upper only (static) |

  So the flags are EOS's live copy of the module's indicators, per
  interface, not per optical channel: no 4.26.14M command prints a QSFP's
  four channels' LOS apart.

  **The mapping.** With eAPI (the deployed transport) `applyPHYDetail` reads
  phy detail for every up port (as for FEC) and for every optical cage with
  a module seated that is down, one command per lane interface, the down
  cages in a batch of their own (eAPI stops a batch at its first error, so
  a cage the switch cannot read costs no FEC counter). `OpticRxAlarm` is
  any lane's RX_LOS, `OpticTxAlarm` any lane's TX_FAULT; a split cage's
  lane port takes its own interface's. An empty cage is not read and never
  sends the flags (`internal/device`: with a module seated only). The DOM
  thresholds no longer set the flags: a reading beyond its alarm is no
  fault (`TestThresholdsAloneSetNoFault`). The SSH transport cannot run
  text, so there the flags stay the old rule as a fallback
  (`applyOpticAlarms`: a receive, transmit or bias reading outside the
  module's alarm thresholds, or a power with no finite reading, on any
  channel); it agrees for a dark receiver and may fault a weak but lit one
  that a UniFi switch would not. `show interfaces transceiver dom
  thresholds` stays in the poll for it.

  **Not closed:** a single dark channel of an unsplit cage (is Et49/1's
  RX_LOS any channel's? every channel of the module was dark or lit
  together), a split module's lanes (no breakout optic), and a real
  TX_FAULT were never seen. There is no lit optic on the switch now (the
  only optic is the dark one; the linked cage is a DAC), so the lit case is
  the 2026-09-19 capture. Live from the branch (a `-collect-once` over eAPI,
  2026-11-15 17:53 UTC): cage 49 (dark, down) `OpticRxAlarm` true and
  `OpticTxAlarm` false, read in the down cages' batch; the DACs in cages 50
  (seated, no link) and 53 (linked, FEC counters still read) and the up
  copper port 1 no fault; the empty cages 51, 52 and 54 not read. The
  controller's alert for it was already raised by the old rule (its record
  held `sfp_rxfault` true on port 49 the same morning), so the deploy
  changes nothing visible for this module. Tests: `optic_flags_test.go`,
  `finite_test.go`.
- FEC codeword counters exist **only in text**: `show interfaces EthernetX phy detail`
  prints `FEC corrected codewords N …` / `FEC uncorrected codewords N …` (first
  number is the counter), and for every port — 10GBASE-T included — `PCS err blocks N`
  (per PCS section) and `PCS high BER ok|…` (printed, not read: no port field
  carries them). Copper ports show
  `Forward Error Correction None` (no LDPC counters exposed). `show interfaces error-correction` is config/status only;
  `... error-correction detail`, `... fec` are invalid on 4.26. The eAPI transport
  runs text via `format: "text"` (`TextRunner`); one command per FEC lane.
- Rogue DHCP replies dropped per port (`RogueDHCPDrops`, anomaly bit 64): the
  `packetCount` of the guard's drop entry in the port's own ACL, `show ip access-lists
  DUI_IP_ACL_<interface>` (§9.6). Read only while the driver has lists; 0 on the live
  read of 2026-11-14 (no traffic on the test ports).

### Aggregates (Port-Channels; removal fixed 2026-11-15)

The controller's `switch.port.N.lag=<id>` is `channel-group <id> mode
active` on every lane of each member, and the Port-Channel carries the
VLAN config (`interface Port-Channel<id>`, the members inherit it). The
device's own groups are numbered by the controller's id (1 up to the
switch's last port); a lane switch's are `1000+10*cage+lag` (§10).

**EOS keeps an emptied Port-Channel.** Measured on 4.26.14M on 2026-11-15
on the two test ports, the switch held off with a pending `commit timer`
session and every change reverted with it afterwards:

- With Ethernet2 and Ethernet54/1 in `Port-Channel5` (the driver's build
  batch), the deployed bridge's reconcile, as before the fix, took both
  out with `no channel-group` and left `interface Port-Channel5` with
  `switchport mode trunk`. `show port-channel` kept listing it ("No Active
  Ports"). The switch's `Port-Channel1..4`, empty since the first capture
  of 2026-09-19, have that shape: three with `switchport mode trunk` (an
  Allow All aggregate's VLANs) and one with nothing (access, VLAN 1, which
  is also what the ACL unbind below leaves). Which batch left each is not
  recorded.
- `no interface Port-Channel<n>` removes the interface and the ACL bound
  to it (the list itself stays, unbound). With members still in it, it
  also takes them out of the group: their `channel-group` lines go. For a
  Port-Channel that does not exist it is silent, no error.
- Any `interface Port-Channel<n>` line re-creates one, empty. An ACL plan
  that unbinds its list from a Port-Channel already removed would do
  exactly that (`interface Port-Channel5` / `no ip access-group X in` left
  a fresh `Port-Channel5`, access, VLAN 1).

What a leftover could do: a later aggregate with the same id joins it as
it is. The driver diffs the Port-Channel's VLANs (read from `show
interfaces switchport`), so those are put right; anything else on it (an
MTU, a description, a list bound by hand) would be inherited unseen. The
driver's own ACL list for it is unbound by the removal and dropped by the
next ACL plan, as for any interface that is no longer a target.

So the plan (`portchannel.go`) removes, at the end of the same batch, every
Port-Channel of its range that has no member once the batch has run --
one the batch just emptied, or one the switch already had empty at the
collect -- with `no interface Port-Channel<n>` after the members' `no
channel-group`. The range is 1 to the switch's last port for the device's
own plan and the cage's nine for a lane switch's (a join's dissolve of the
lane groups removes theirs too); an attached lane switch's groups are never
the device's to remove, and anything above the ports is left but for one
case: the nine of a cage with no lane switch attached are the device's plan's
for this removal only, so an empty one a detached lane switch left goes too,
and one with members stays with a note naming them (`detachedLaneChannels`,
`docs/drivers/breakout.md` §7c; captures `lane-po-empty/`, `-removed/`,
`-joined/`, tests `lanes_detached_test.go`). A Port-Channel
that carries a line the driver never writes there (anything but the
`switchport` VLAN lines and the binding of a `DUI_IP_ACL_` list: a
description, an MTU, an address, another list) was made by hand: it stays,
with a note in the log. A removal changes no port, so the first-push hold
does not wait on it; it counts in the apply's change total, as a
Port-Channel's VLAN write does. After the batch the collector forgets the
removed Port-Channels' VLANs and ACL bindings, so nothing re-creates one
before the next collect.

The captures (`docs/fixtures/arista-eos-4.26.14M/empty-po-*`, one sanitizer
run): `leftovers` (Port-Channel1..4 empty), `lag5` (the aggregate built),
`lag5-removed` (the old removal's result), `lag5-acl` (a list of its own
bound to Port-Channel5), `lag5-removed-fixed` (members out, then `no
interface`), `none` (after the four leftovers were removed by hand on
2026-11-15; the switch has no Port-Channel since). `portchannel_test.go`
holds the build, the removal, the leftovers, the hand-made case and
idempotence to them.

## 5. Identity for the UniFi descriptor

From `show version`: `systemMacAddress` (the bridge should present the Arista's real MAC so
the controller's client list and LLDP data line up), `serialNumber`, `modelName`, `version`.
The firmware string the controller sees is digits and dots, as a real device's is:
`4.26.14M` goes out as `4.26.14` (`device.WireVersion`, `docs/wire-shapes.md` §5).

## 6. Not on this switch / not used

- gNMI is disabled (`show management api gnmi` → `enabled: false`); the driver polls eAPI instead.
- No PoE. No `show poe`.
- No LED control, so locate only reports `locating`.
- No per-port L2 MTU (`l2 mtu` unsupported): jumbo frames are always forwarded and UniFi's
  "jumbo off" is logged, not applied. No per-port LLDP-MED toggle on 4.26 either.
- **No rogue-DHCP-server protection in EOS's own DHCP snooping.** UniFi's "Rogue DHCP Server
  Detection" (Global Switch Settings, site-wide; `switch.dhcp_snoop.status`) drops DHCP server
  replies from untrusted servers. EOS 4.26's `ip dhcp snooping` is a different feature: it
  intercepts DHCP on the listed VLANs to insert Option 82 (`ip dhcp snooping information
  option`) or to bridge them (`ip dhcp snooping bridging`); there is no trusted-port model (`ip
  dhcp snooping trust` is `invalid command`, probed 2026-09-20 in an aborted config session).
  Enabled without the information option it reports "not operational" on every VLAN and does
  nothing. The guard is therefore built from ingress ACLs, one per interface (§9), claimed since
  2026-11-14; until then the controller never sent the key (verified 2026-09-20: it sent
  `enabled`/`disabled` only while the claim was in place).

## 7. In-band management (2026-09-20)

The bridge reaches the switch at `Vlan1` (`ip address <in-band address>/<mask>`, default
VRF, same VRF eAPI and SSH listen in) so the management address sits behind
the 100G uplink like a UniFi switch's. `Management1` is addressless with
`no lldp transmit` / `no lldp receive`. EOS refuses two interfaces in one
subnet in the same VRF, so the address had to *move*, not be added.

Moving a management address remotely: use a configuration session with a
timed commit — `configure session X`, the changes, `commit timer 00:03:00`;
verify over the new address; confirm from exec mode with
`configure session X commit` (entering the session again fails with
"pendingCommitTimer"); then `write memory`. A stale pending session blocks
every other commit ("another session … is pending commit timer") — abort it
with `configure session X` + `abort`. eAPI over the old address times out
once the address moves; that is expected.

## The switch's own address

The controller pushes the device's IP Settings in every system_cfg, and the
driver applies a **static** setting (no key since 2026-10-31) to the
interface that carries the address the bridge itself connects to (Vlan1 on
this switch, in-band; see [`adding-a-device.md`](../adding-a-device.md) §2c). "Using DHCP" is declined on this driver with a
logged reason: a move is confirmed by dialling the new address, and a lease
cannot be known in advance, so the switch keeps its static address. The pushed form on 10.6.106 is
`netconf.1.ip` / `netconf.1.netmask`, `route.1.gateway` (with
`route.1.ip=0.0.0.0`) and `resolv.nameserver.N.ip`.

An address change severs the bridge's own connection, so it is made inside a
**configuration session committed with a timer** (`configure session
dui-address-<suffix>` … `commit timer 00:02:00`, verified on 4.26.14M, fixture
`show-configuration-sessions.txt`): the switch applies the change at once and
reverts it by itself unless it is confirmed. The driver then dials the switch
at the new address; only if `show version` answers there does it confirm
(`configure session dui-address-<suffix> commit`, then `write memory`) and switch its
own transport over. If the new address does not answer, it returns an error
and lets the timer put the old address back. The apply is a diff against the
running configuration, so re-sending what the switch already has does
nothing. While a timed session is unconfirmed the driver saves nothing
(`write memory` would make the unconfirmed address the start-up one) and
writes no ports: a revert would take them back.

After a successful move the bridge keeps working at the new address until it
restarts; the operator then updates `url:` in the config file.

## 8. Fan Mode (built 2026-11-07; verified live 2026-11-14)

UniFi's Fan Mode (Default / Quiet) mapped onto EOS 4.26. The switch was
off the network when it was built. On 2026-11-14 every return-day step
below ran on it: Quiet applied through the deployed bridge, seven hours
of temperatures under it, a Default round trip and back, and the UI
checked. The switch runs Quiet.

**Where the mode comes from.** Not from the controller: Network 10.6.109
keeps `sys_fan_mode` only for a gateway (UDM, UXG), never for a switch, so
no switch gets a Fan Mode panel or a `system.fan.mode` push
(`docs/drivers/sonic.md` §11.15). It is the device's `fan_mode: default |
quiet` in `config.yaml`; unset leaves the fans alone. The loop compares it
with the mode the driver read back on every collect and calls
`ApplyFanMode` only when they differ (`internal/informloop/fanmode.go`).
The inform still reports `sys_fan_mode` (caps 3, the current mode).

**What EOS offers.** Three settings (Arista's manual, *Environment
Commands*, and the switch's own CLI help on 4.26.14M, read 2026-11-14 in
an aborted session: `environment-fan-speed-help.txt`):

- `environment fan-speed auto` (the default; `no environment fan-speed` /
  `default environment fan-speed` restore it) -- the switch's own thermal
  control. Each temperature sensor has a target, overheat and critical
  threshold, and the fans follow the sensors.
- `environment fan-speed override <percent>` -- a **fixed** speed, 30 to 100
  % of maximum, held "regardless of the switch temperature conditions".
  Arista calls it unsupported outside its engineers' direction, and some
  editions of the page say it can void the warranty (the 7160 is past its
  end of software support).

- `environment fan-speed minimum <percent>` -- "Set a minimum value for fan
  speed algorithm", 30 to 100 %. The manual consulted on 2026-11-07 did not
  list it and this section said there was none; the switch offers it. It is
  a floor under the automatic control, which can still raise the fans
  above it.

The 4.26.14M JSON of `show system environment cooling` carries
`coolingMode` (`"automatic"`), `overrideFanSpeed` (0) and `minFanSpeed`
(0, presumably the `minimum` setting; not set to check).

**`minimum` does not give a quieter mode.** Its range starts at 30 %, and
under auto the fans already run above that (43 % on 2026-11-14) to hold
the CPU sensor at its 60 °C setpoint. A floor at or below the speed the
control chooses changes nothing, and none can go lower. Only the override
runs the fans slower than the automatic control does, so Quiet stays the
fixed override. The floor could make a "never below N %" mode, which UniFi
does not have.
The manual does not say whether an override still lets the alert threshold
("all fans run at maximum speed") raise the fans; the overheat shutdown
(`environment overheat action`, shutdown by default) is separate and left
alone.

The capture under auto: all four fan trays at 42 %, the PSU fans at 32 %,
29 °C ambient, the hottest sensor 63 °C against its 60 °C target (overheat
90, critical 95). On 2026-11-14 (step 1 below), six days after the switch's
return: the trays at 43 %, the PSU fans at 33 % ("FW Override", the
supplies' own), ambient 29 °C, the CPU sensor 60.4 °C against its 60 °C
setpoint (alert 90, critical 95), the switch chip 50.4 °C (setpoint 75,
alert 95), every other sensor 25 to 45 °C below its alert limit
(`show-system-environment-cooling-auto-20261114.json`,
`show-system-environment-temperature-auto-20261114.json`).

**The mapping** (Clint, 2026-11-07: "fixed override unless the arista can
do stepping on top of the 30%", then "quiet is the floor you can set"; EOS
documents no stepping on top of an override):

> **Quiet is a fixed speed, not a floor.** EOS's `minimum` is a floor the
> thermal control can raise, but it cannot take the fans below what the
> control chooses (above). The only knob that runs them slower is the fixed
> override, and the lowest value EOS accepts is **30 %** (confirmed on
> 4.26.14M, 2026-11-14). Under Quiet, EOS's automatic control does not
> raise the fans as the switch heats up. Only the undocumented alert
> threshold and the overheat shutdown act. Clint was told this before the
> merge (2026-11-07).

| UniFi | EOS | Read back from `show system environment cooling` |
|---|---|---|
| Default | `no environment fan-speed` (auto) | `overrideFanSpeed` 0 (captured) |
| Quiet | `environment fan-speed override 30` | `overrideFanSpeed` 30, `coolingMode` `manual` (captured 2026-11-14) |

Both modes are offered (`System.FanModes`). The write is a diff against
the poll: nothing when the switch is already in the configured mode, and an
override set by hand at any other speed reads as neither mode and is put
back to the configured one on the next collect. One batch: `enable`,
`configure`, the command, `end`, `write memory` (`fanmode.go`; tests in
`fanmode_test.go` and `internal/informloop/fanmode_arista_test.go`).
`coolingMode` is not read (`manual` under the override, `automatic`
without, both captured). **The trays do not run at 30 % under `override
30`**: `show system environment cooling` reports them at a Config Speed of
39 % and an actual 38-39 % (against 43-44 % under auto), the PSU fans at 30
% configured, 33 % actual; the line above the table says "Fan speed override
mode enabled at 30%". How EOS maps the override's percentage onto the
trays is not documented; the reading did not move over seven hours.

**The return-day steps** (in this order; each output recorded, scrubbed
with `scripts/sanitize-arista-eos.py` and committed under
`docs/fixtures/arista-eos-4.26.14M/`). All ran on 2026-11-14:

0. **Done 2026-11-14.** The deployed bridge carries this code: its last
   payload for the Arista (`payload-last.json` on the state volume) reports
   `sys_fan_mode` `{"caps":3,"mode":"default"}`, which only the Fan Mode
   code sends. The Arista's entry in the deployed `config.yaml` has no
   `fan_mode` (read, not changed).
1. **Done 2026-11-14.** Read-only: `show system environment cooling` and
   `show system environment temperature` under auto, the baseline for 3
   (numbers above; `show-system-environment-cooling-auto-20261114.json`,
   `show-system-environment-temperature-auto-20261114.json`). A
   `-collect-once` from a build of this tree read the switch as Default,
   all four trays at 42 %.
2. **Done 2026-11-14.** The syntax on 4.26.14M, in a session that was
   aborted, not committed: `environment fan-speed ?` is `auto`, `minimum`
   and `override`; `override ?` and `minimum ?` are both `<30-100>`;
   `show configuration sessions` was empty and no `fan-speed` line was in
   the running config afterwards (`environment-fan-speed-help.txt`). The
   range starts at 30, so `quietFanPct` stays 30.
3. **Done 2026-11-14 10:55 MST** (the deployment's `fan_mode: quiet`,
   bridge restarted): EOS has `environment fan-speed override 30` in the
   running and startup configuration, `show system environment cooling`
   reads `coolingMode` `manual`, `overrideFanSpeed` 30
   (`show-system-environment-cooling-override30.json`). As planned:
   Quiet: `fan_mode: quiet` on the Arista in `config.yaml`, bridge
   restarted. The bridge log shows `fan mode default -> quiet` and one batch
   with `environment fan-speed override 30`, and
   it must not fail on the CLI's override warning (the SSH transport fails
   a batch on any `% ` line; eAPI returns warnings apart). Capture `show
   system environment cooling` (as `show-system-environment-cooling-
   override30.json`) and `show running-config`; the next cycle writes
   nothing.
4. **Done 2026-11-14.** A 16-minute watch right after: the CPU sensor went
   from 62.7 °C to between 65.1 and 67.0 °C, every other sensor within 2 °C
   of its start. Seven hours later (17:07 MST, 30 °C ambient): the CPU
   sensor 67.7 °C (setpoint 60, alert 90, critical 95), the CPU board 47.0
   (alert 75), the switch chip 52.2 (alert 95), every other sensor 33 °C or
   more below its alert limit
   (`show-system-environment-temperature-override30-20261114.json`). The
   CPU sensor holds about 22 °C of margin; Quiet stays. As planned:
   watch `show system environment temperature` for 15 minutes under Quiet:
   every sensor must stay below its overheat threshold. If the hottest
   sensor climbs toward overheat, set Default and record the numbers here;
   do not provoke the alert threshold to see whether it overrides the
   override. The one to watch is the CPU sensor: under auto at 43 % it sits
   at its 60 °C setpoint (2026-11-14), so at 30 % it will settle above
   that; its alert limit is 90 °C. The switch chip (50 °C against 95) has
   more room.
5. **Done 2026-11-14 17:08 MST.** `fan_mode: default` in the deployed
   `config.yaml`, the container restarted: the bridge logged `fan mode quiet
   -> default` 33 s after the restart; the running configuration has no
   `fan-speed` line, the cooling output reads `coolingMode` `automatic`,
   `overrideFanSpeed` 0, the trays at 43-44 % configured, 42 % actual
   (`show-system-environment-cooling-default-20261114-after-quiet.json`).
   Then `fan_mode: quiet` again and a second restart (17:10): `fan mode
   default -> quiet`, the override back, the trays at 39 %. Each restart
   took every bridged device in the container offline for about 20 s; all
   eight informed again within a minute. As planned: Default:
   `fan_mode: default`, bridge restarted: `no environment fan-speed`, the
   cooling output back to `overrideFanSpeed` 0 and `coolingMode`
   `automatic`, the fans back to the baseline from 1.
6. **Done 2026-11-14, Network 11.0.99.** The UI's device panel → Settings
   for the Arista lists Name, Device Tags, IP Settings, Power & Resiliency
   and Advanced (Global Switch Settings, Spanning Tree Protocol Priority,
   SNMP, LED, Set Replacement Device, Load Configuration, Manual Firmware
   Update, Locate, Restart, Remove): no Fan Mode. The stored record
   (`stat/device`) has `has_fan`, `fan_level` and `fan_table` and no
   `sys_fan_mode`, although the inform sends it. Network 11.0.99 keeps
   10.6.109's behaviour: a switch's mode is the device's `fan_mode:`.
7. **Done 2026-11-14.** `TestFanModeQuietFromOverrideCapture`
   (`live_captures_test.go`): the override capture reads as Quiet, Quiet
   again writes nothing, Default writes the batch the round trip ran. The
   standing setting is `fan_mode: quiet` on the Arista's entry.


## 9. DHCP guarding, rogue DHCP reporting and switch ACLs (2026-11-14)

The controller's pushes for both features were captured on Network 10.6.109
from an ECS Aggregation, which claims them: `switch.dhcp_snoop.status` with
one `switch.dhcp_guard.N.*` group (VLAN, server) per trusted DHCP server of
each guarded network, and the switch ACL rules as `switch.acl.ip.N.*` and
`switch.acl.mac.N.*`. The keys, what each UI setting sends and the scrubbed
fixtures are in [`sonic.md`](sonic.md) §11.7.2; the controller sends a
switch only the guards of the VLANs it carries (§11.7.7 there). This section
is the EOS half. The code is `acl.go` (lists, plan, session) and
`acl_counters.go` (read-back, counters).

The guard was first built on 2026-11-01 as one shared list with a
`vlan N 0xfff` qualifier on each rule, while the switch was unreachable.
The measurements of 2026-11-14 (§9.1) showed that design could not work,
and it was replaced before it ever ran.

### 9.1 What the 7160 does with an ACL on 4.26.14M (measured 2026-11-14)

All of this was done on the two test ports (Ethernet2, copper, unused;
Ethernet54/1, an empty cage), inside configuration sessions that were
committed under `commit timer` and then aborted, or never committed. After
each, the running config, `show ip access-lists summary`, `show platform
acl` and the chip's port ACL table were read back empty. The commands and
outputs are fixtures in `docs/fixtures/arista-eos-4.26.14M/`.

- **No VLAN match.** A rule written `deny vlan 1 0xfff udp any eq 67 any
  eq 68` is stored as `deny udp any eq bootps any eq bootpc`: the JSON keeps
  `vlan.id` 1 with `vlan.mask` 0, which is any VLAN
  (`show-ip-access-lists-DUI_PROBE.json`). The masks `0xfff`, `4095` and
  `0x0fff` and VLANs 1, 10 and 4010 all came out the same way
  (`show session-config diffs` in an uncommitted session). The list's
  summary then says "Some rules are not fully supported by hardware"
  (`notFullySupportedByHardware: true`,
  `show-ip-access-lists-summary-vlan-qualifier.json`), and the chip's ACL key
  profile lists SIP, DIP, ports, protocol, DSCP, TTL, MACs and TCP flags, no
  VLAN (`show platform xp acl`, the MGKS table). **The 2026-11-01 design
  would have applied every guarded VLAN's server list to all VLANs at once**:
  VLAN 1's drop would have dropped VLAN 2's trusted replies.
- **One list on two interfaces is one set of entries.** `DUI_PROBE` bound
  to both test ports: one hardware ACL id (`ipv4PAcl:1`, PortCfg `PAclId` 1
  for both ports), one set of four entries, one counter index per entry
  (`show-platform-xp-acl-one-list-two-ports.txt`). A per-entry count would
  be the sum over every port carrying the list.
- **Separate lists are separate.** Two lists, one per test port: ids 1 and
  2, each with its own entries and its own counter indices
  (`show-platform-xp-acl-per-port-lists.txt`). No "not fully supported"
  flag without the VLAN qualifier.
- **Counters.** `counters per-entry` in a list (offered on 4.26.14M; the
  built-in `default-control-plane-acl` carries it) gives each rule
  `counterData.packetCount` in `show ip access-lists <name>` JSON; a rule
  nothing has matched has an empty `counterData`, a remark none
  (`show-ip-access-lists.json` holds real counts on the control-plane list).
  The counter indices were handed out downwards from 4095. The pool's size
  was measured the same afternoon (next section).
- **Cost.** A permit `udp host S eq 67 any eq 68` took two hardware entries,
  the drop and the closing `permit ip any any` one each. The MaskGroup
  tables hold 8192 entries each; `show hardware capacity`'s ACL rows lagged
  what the chip table showed and are not used for sizing.
- **A session pending its timer aborts at once**: `configure session NAME
  abort` reverts it with no wait for the timer (all four runs). The revert
  is a config replace from the timer's checkpoint
  (`%SYS-5-CONFIG_REPLACE_SUCCESS`), logged about 4 s after the command
  returns: a read in those seconds still shows the session's change
  (2026-11-15).
- **Hitless update is offered.** `hardware access-list update
  default-result permit` exists on this switch's CLI (the 2026-11-01 notes
  said, from the manual, that it does not). Measured 2026-11-15 (§9.7 item
  1): it removes a rewrite's drop by letting all traffic pass for the
  window instead; the driver does not set it.
- **No MAC ACL on a switchport.** `mac access-list` exists (with a `vlan`
  qualifier), but `mac access-group` is "Unavailable command" on an Ethernet
  interface. MAC rules cannot be applied (§9.2).
- **EOS's own DHCP snooping** is still Option-82 insertion and bridging only
  (`ip dhcp snooping ?`: `bridging`, `information`, `vlan`; §6).

**The chip's ACL capacity (measured 2026-11-14, afternoon).** These probes
sized the IP rules claim (§9.4). They ran on the same two test ports, with
the empty Ethernet54 cage split (`speed 25g`) inside the session for four
lanes, five interfaces in all. Each probe was one session: lists of
generated rules (documentation addresses only), `commit timer 00:05:00`,
the reads, then `abort`. The outputs are in
`docs/fixtures/arista-eos-4.26.14M/acl-capacity/` (README there):

- **ACL counters are one pool of 4095 for the whole chip** (counter indices
  1-4095; 0 is "no counter"). One list of 4096 counted rules used all 4095
  and left one rule without a counter. Five lists of 819 counted rules each
  (4095) used every index, all rules counted. Five of 820 (4100) left 20
  entries (10 rules) without a counter, some in the middle of a list. **EOS reports no
  error at the commit when the pool runs out.** The only sign is the
  summary: the list is marked `[incomplete statistics]` in the text and
  `countersIncomplete: true` in the JSON
  (`show-ip-access-lists-summary-counters-incomplete.json`). A rule
  without a counter still filters.
- **Hardware entries.** A counted rule took two entries in the six
  MaskGroup hash tables (8192 entries each) and an uncounted one took one.
  Rule shape made no difference: a TCP port match, a source host, a
  source prefix with a destination host and port. Five uncounted lists of a
  guard and 4000 UniFi-shaped rules each (20020 rules) programmed with no
  error as 20094 entries. The MaskGroup key-profile (MGKS) tables used 12 to
  24 entries per list. The prefix transform tables (1536 per side) take one
  slot per distinct prefix, shared by every list.
- **ACL ids** were assigned 1-5 in bind order, one per list, and the five
  lists of one probe programmed independently. No more interfaces could be
  bound: ACLs on subinterfaces are "Unavailable command (not supported on
  this hardware platform)" (`08-subinterface-acl.txt`; Ethernet2 as a
  routed port with 70 subinterfaces). Whether some id limit lies between 5
  and 72 was not measured. Nothing in the tables pointed to one.
- **What EOS refuses:** a rule matching DSCP is accepted with "dscp not
  supported" and the list flagged "not fully supported by hardware". 1000
  such rules (with TTL) failed to program: "Error in ACL commit ...
  Insufficient HW resources", `%ACL-3-COMPUTATION_FAILED`, and "Not all ACLs
  are programmed in the hardware!" -- while the summary still listed the
  list "Active on Ingress". **"Active" in the summary is not proof of
  programming**; the commit's `! Error in ACL commit` and the summary's
  warning line are. UniFi's IP rules carry no DSCP or TTL.
- **What the probes left behind:** nothing in the configuration, the
  MaskGroup tables or the sessions. The prefix transform tables kept the
  last probes' prefixes listed (101 and 251 entries). A prefix an earlier
  probe had left there was gone by the next probe, so the slots are reused;
  whether a full table is reclaimed was not measured. Splitting the test
  cage also made the deployed bridge log a new layout for port 54 four
  times, rename that port in the controller each time (it reads
  `Ethernet54/1` again after the join), and once log the cage's other
  lanes errdisabled (`speed-misconfigured`) while a probe had only lane 1
  at 25G. Nothing was written to the switch by the bridge during the
  probes ("0 of 54 ports changed" on each push).

### 9.2 The mapping

**One IPv4 ACL per interface, `DUI_IP_ACL_<interface>`** (`/` written `-`:
`DUI_IP_ACL_Ethernet54-1`), bound inbound, with `counters per-entry` when it
carries a guard. The
targets are every Ethernet lane not in an aggregate and the Port-Channel of
every aggregate; `Management1` and VLAN interfaces never. (Not yet for a
split cage whose lanes are in an aggregate or belong to a lane switch: the
rules look at the cage as a whole there, and `dhcp_guard: edge` guards none of
its lanes. Found in the 2026-12-28 review, not fixed.) `edge` also leaves out
any port whose LLDP neighbour calls itself a bridge, and a host can say that:
use the default, `exact`, where hosts are not trusted. An interface takes
one IPv4 ACL inbound, so a port's guard and the IP rules share its list:

```
counters per-entry                               (only with a guard block)
10 remark disunified dhcp-guard <hash>
20 permit udp host <server> eq 67 any eq 68      (one per trusted server of the port)
30 deny udp any eq 67 any eq 68                  (the guard's drop: its counter is the rogue count)
   remark disunified ip-rules <hash>
   <the controller's IP rules, in its order>
   remark disunified default
   permit ip any any
```

A list exists only on an interface that has a guard or IP rules; with
neither it is unbound and deleted. This is the body the driver rendered
for the two test ports and that ran on the switch
(`session-dui-acl-test-ports.txt`; `TestACLPlanIsTheBodyRunLive` holds the
plan to it, and planning again from the captured result writes nothing).

**Which ports are guarded.** UniFi guards per VLAN (a VLAN with no server
list is not guarded), and the 7160 cannot match a VLAN. The guard is
therefore decided per port, from the VLANs the port carries (its access
VLAN, or its trunk's native and allowed VLANs, every VLAN for `allowed vlan
all`), and on a guarded port it trusts the servers of every guarded VLAN it
carries. `options.dhcp_guard` picks the rule:

- **`exact` (the default): a port is guarded only when every VLAN it
  carries is guarded.** The guard then drops exactly what UniFi asked to
  drop, with one widening: a server trusted on one of the port's VLANs is
  trusted on its other VLANs too. **It never drops a reply UniFi did not
  ask to drop.** Its reach depends on the site: on a switch where every
  port is a trunk carrying every VLAN (UniFi's default port profile) and
  some network is unguarded, no port is guarded. The driver logs each
  skipped port with the unguarded VLANs it carries.
- **`edge`: every port carrying a guarded VLAN is guarded, except the
  uplink, the port the gateway's MAC is learned on, and every port whose
  LLDP neighbour is a bridge.** Behind those sit the gateway and other
  switches, where servers of unguarded VLANs answer. On a guarded edge port
  a DHCP server of an unguarded VLAN is dropped too, unless it is listed in
  some network's DHCP Guarding. With no exempt port known the driver falls
  back to `exact` and logs it.

`exact` is the default because it cannot cut a network's DHCP; `edge` is
what makes the guard (and the alert) reach client ports on a site of
all-VLAN trunks. Which one a deployment runs is the operator's choice, made
per device in `config.yaml`; UniFi has no setting for it, its own switches
being able to match a VLAN.

- **The guard comes first**, so a reply from an untrusted server is dropped
  even where a UniFi Allow rule would let it through, as on the DX010.
- **IP rules** map field for field (built 2026-11-01, unchanged):

  | Model (from the push) | EOS |
  |---|---|
  | Permit / Block | `permit` / `deny` |
  | protocol All / TCP / UDP | `ip` / `tcp` / `udp` |
  | a side's prefix, none | the prefix (`host A` for a /32), `any` |
  | one port | `eq N` |
  | the range `1-65535`, or none | nothing (any port) |
  | any other range | `range A B` (the UI refuses ranges; never pushed) |

  A port on an All rule cannot be written in EOS and is refused, and one
  rule that cannot be written holds the whole rule list (a partial list
  could let through what a later Block meant to stop). The rules go into
  every interface's list.
- **Counters only where they are read.** A list with a guard block is
  counted: its drop entry is the port's rogue DHCP count (§9.6). A list
  holding the IP rules alone is not, since nothing reads a rule's count. Its
  rules then take one hardware entry each instead of two, and none of the
  4095 counters (§9.1). If the guarded lists together would need more
  than the 4095 counters, no list is counted and the driver logs it, so no
  guard reports a 0 from an entry that got no counter. The filtering is the
  same either way. A list going from counted to not is rewritten with
  `no counters per-entry`.
- **At most 32 IP rules** (the claim, §9.4); a longer list is held whole,
  like one with a rule EOS cannot write.
- **The closing `permit ip any any`** makes UniFi's default-allow hold over
  EOS's implicit deny. An IPv4 ACL does not see non-IP traffic such as ARP,
  or IPv6 (not measured: no traffic on the test ports).
- **Diffing by remark.** Each block's remark carries a hash of the lines the
  driver rendered; a list is current when its blocks' hashes and line counts
  match, it has `counters per-entry`, no line outside a block, and it is
  bound where it should be, and is counted exactly when it should be. EOS rewrites rules for display (`eq 67` reads
  back as `eq bootps`), so text is never compared. A block the controller
  leaves alone (snooping not pushed, rules held) is carried over as the
  switch shows it. A rewrite removes every sequence number (`no SEQ`) and
  writes the lines at 10, 20, 30 ...; only the changed interfaces' lists are
  touched.
- **An interface that already carries another IPv4 ACL inbound is left
  alone and logged.** The captured switch has a hand-made `mDNS-block`
  list, bound nowhere.
- **MAC rules are refused** (`max_custom_mac_acls` 0): no MAC ACL binds to a
  switchport on the 7160 (§9.1).
- The shared `DUI_IP_ACL` of the first design is removed if found; it was
  never deployed.

### 9.3 Never cutting off management

The bridge reaches the switch in-band, through the uplink. Every ACL change
is made like an address move (§7):

1. Open `configure session dui-acl-<suffix>` (a name of its own for every
   change, below), make the changes, then `commit timer 00:02:00`. The switch applies the change at once and reverts it by itself
   unless it is confirmed.
2. Wait five seconds, because the hardware is programmed after the commit
   returns.
3. Dial the switch on a **new** connection and ask for `show version`.
4. Only if that answers, confirm the session (`configure session
   dui-acl-<suffix> commit`) and `write memory`.

**Every change opens a session of its own** (`dui-acl-<suffix>`,
`dui-address-<suffix>`, the suffix from the time). EOS 4.26.14M keeps its
last completed session by name ("Maximum number of completed sessions: 1")
and will not enter it again. The driver used the fixed name `dui-acl` until
2026-11-14, when the first end-to-end IP rule round (§9.8) showed it: the
rule went in, and its removal three minutes later failed with "Cannot enter
session dui-acl, it is already complete" (and the abort with "Too late to
abort; session already committed"), and would have failed on every cycle
after. `no configure session NAME` deletes a completed session, but fails
for a name that does not exist, so the driver does not rely on it. The
deployed bridge carried the fixed name until this fix is deployed: each of
its ACL changes worked only after the completed `dui-acl` record was
deleted by hand.

The driver asks the loop for a 60-second write budget (`devicemodel.ApplyBudget`).
If the budget runs out first, the change is not confirmed and reverts; that
is not taken to mean that the rules cut the bridge off. If the switch does
not answer, the driver leaves the timer to revert and **holds that change**
until the controller's rules differ. A batch EOS rejects is aborted. A
pending session blocks every other commit, the address session included,
until it is confirmed, aborted or reverted; plain `configure` batches still
work on EOS, so the driver itself holds its port writes and its `write
memory` until then. An ACL change is not started while the controller does
not answer: the probe that confirms it could not succeed. In `exact` mode the uplink is never guarded when it
carries an unguarded VLAN; in `edge` mode never at all.

**A rule set that would block the bridge's own connection is held** before
anything is written, as the `sonic` driver does (`docs/drivers/sonic.md`
§11.7.6). The IP rules are bound on the uplink too. A Block that matches
TCP to the address the bridge dials (the configured host, resolved when it
is a name), on the port it dials (eAPI's: 443 unless the URL names
another; SSH's: 22), with no earlier Allow covering it, keeps the switch's
rules as they are and logs which rule
(`devicemodel.IPRulesCutManagement`). The bridge's address as the switch
sees it is not known to the driver (eAPI from a container passes NAT), so
every source counts: an Allow limited to some sources is not taken to
cover the bridge. The commit timer still backs this up for what the check
cannot see. Whether the 7160 applies an ingress port ACL to traffic
addressed to the switch itself was not measured; the check assumes it
does.

### 9.4 Claims

- **DHCP snooping is claimed** (`feature_caps` 128) since 2026-11-14: the
  guard's lists were programmed and read back active on the switch, the
  read-back runs in the poll, and the default mode never drops what UniFi
  did not ask to drop. With Rogue DHCP Server Detection off (the site's
  setting on 2026-11-14) the controller pushes `switch.dhcp_snoop.status=disabled`
  and nothing is written.
- **IP rules are claimed** (`max_custom_ip_acls` **32**) since
  2026-11-14, sized for the worst case: every interface of the switch
  carrying the guard and all 32 rules. That is 72 interfaces with every
  cage split (48 copper + 6 x 4 lanes; 57 on the captured switch). A
  guarded list counts S trusted servers + 1 drop + 32 rules + 1 closing
  permit. 72 x (S + 34) fits the 4095 counters for S up to 22 trusted
  servers per port, and takes 144 x (S + 34) hardware entries, about 8000
  at S = 22, well inside the 20094 five lists held without an error (§9.1).
  Beyond 22 servers per port the guard still filters but no list is counted
  (§9.2), so the claim never depends on the counters. One list took 4097
  rules without an error (§9.1), far beyond 32. More than five lists at
  once was measured live on 2026-11-14 (§9.8): the driver's list on all 57
  interfaces, 57 port ACL ids in the chip's PortCfg table (1-57), every
  list active, no commit warning, both for one IP rule and for the guard. **A list the hardware cannot
  program does not fail the commit**: EOS prints `! Error in ACL commit
  ... Insufficient HW resources` and commits anyway (§9.1), and the
  summary's "Active" does not show it. **Since 2026-11-15 the driver reads
  the warning** (`ConfigWarner`, `docs/fixtures/arista-eos-4.26.14M/
  acl-commit-warning/`): eAPI returns it in the `commit timer` command's
  own result (`{"warnings": ["Error in ACL commit, configuration may
  differ from hardware (...)"]}`, every other result `{}`), the CLI over
  SSH as a `! ` line ending ` at line N`; both carry the same text. A
  commit that reports it is aborted at once (never confirmed), and the
  same change is held with a note naming the lists it wrote until the
  controller's rules change, as an unreachable switch's change is. The
  warning names no list. The summary has a switch-wide `warnings` entry
  ("Not all ACLs are programmed in the hardware!") meanwhile, which the
  read-back logs with the lists' status. Provoked on test port 2 with
  1000 DSCP+TTL rules through eAPI and over SSH, each aborted. Within the
  claim the measured room makes it unlikely. The ECS
  claims 512 and the DX010 128. 32 is what this chip's counters allow on
  every port at once.
- **MAC rules are not claimed** (§9.1).

### 9.5 The DHCP rate question (anomaly bit 32)

UniFi's "Incoming DHCP packets exceed 300/sec on <device> Port N" is a
switch's own per-port DHCP rate limit dropping frames (`DHCPRateDrops`).
**EOS 4.26.14M on the 7160 has no such limit**, and nothing in the driver
fills the field. What was looked at, all on 2026-11-14:

- DHCP configuration: `ip dhcp snooping ?` is `bridging`, `information`,
  `vlan`; on an interface `ip dhcp ?` is `relay`, `snooping`. There is no
  rate or limit keyword. `show running-config all section dhcp` lists the
  relay and snooping defaults and nothing more.
- Control-plane policing: `show policy-map type copp copp-system-policy`
  has no DHCP class (bootps/bootpc reach the CPU through
  `default-control-plane-acl` line 90). CoPP shapes traffic to the CPU for
  the whole switch, not per port.
- A QoS policer per port: `class-map type qos` matching an ACL for UDP
  67/68, `policy-map type quality-of-service` with `police rate`, bound with
  `service-policy type qos input`. It programmed on both test ports
  ("Hardware programming status: Successful"; `show hardware capacity` read
  one entry in each PolicerSDE table and seven in QosTcamV4 while it was
  bound, and 0 used after its abort. Another session set and removed
  storm-control on the same test ports that hour; neither port carried it at
  the probe's time, as far as that session's log shows) with per-interface counters in the JSON
  (`show-policy-map-interface-Ethernet2-counters.json`). But the rate is in
  `bps`, `kbps` or `mbps` only (no packets per second), and the JSON says
  `redCounter: false`: only conforming packets are counted on this
  platform, so no count of the dropped frames has been shown to exist.
- `show platform xp counters drop` counts `IACL drop action` and `POLICER
  ACL` for the whole chip, with no port.

A policer would put a byte-rate cap on every port's DHCP, the uplink
included, would not match UniFi's packet rate, and would report nothing.
**It is not built.** A PR that wants it needs traffic on a test port showing
a policer's exceeded count increase, and a packet-to-byte rate argument the
controller's 300/sec can be held to.

### 9.6 Rogue DHCP reporting (anomaly bit 64)

`Port.Health.RogueDHCPDrops` is the count of DHCP server replies the guard
dropped on that port; `internal/device` turns its growth between informs
into bit 64, which the controller shows as "Rogue DHCP server detected on
<device> Port N".

- **Read** on every collect, only while the driver has lists: one batch of
  `show ip access-lists summary` and `show ip access-lists <list>` for each
  of its lists (about 15 KB of JSON per list). The count is the
  `packetCount` of the guard block's drop entry (the `deny` lines between
  the `dhcp-guard` remark and the next remark).
- **Attribution is exact**, because each interface's list is its own
  hardware ACL with its own counters (§9.1). The lanes of a split cage are
  summed into their port. An aggregate's list is reported on its first
  member, the port UniFi shows the aggregate by. A list bound to more than
  one interface (only by hand) is reported on none: its count is a sum.
- **The read-back** also compares each list's configured and active ingress
  interfaces and its `notFullySupportedByHardware` flag, and logs any
  difference when it changes.
- A rewrite of a port's list starts its counters at zero; the device layer
  raises no bit on a decrease.
- A failed read is logged and leaves the counts unreported for that cycle.
- A list the summary flags `countersIncomplete` (some entries got no
  counter, §9.1) reports no count, and the read-back logs it.

**Verified live:** a `-collect-once` from this branch's build, run while
the two test lists were on the switch, read them and reported
`RogueDHCPDrops` 0 on Ethernet2 and Ethernet54/1 (no traffic was sent).
**A count above zero, 2026-11-14 (§9.8):** with the driver's guard on the
uplink, seven forged replies were dropped and counted, a `-collect-once`
reported `RogueDHCPDrops` 7 on port 1 (0 on port 53), and the deployed
bridge's inform raised the controller's "Rogue DHCP server detected" alert
for port 1. A list written outside the bridge is counted in the first
collect that sees it: the read-back takes its lists from the same collect's
running config (`TestACLWrittenOutsideIsCountedAtOnce`, 2026-11-15; an
earlier note here said one cycle later). The alert came in the inform after
the frames because that is the first collect after them.

### 9.7 What waits

1. ~~**Traffic through the guard**~~ -- done 2026-11-14 on the uplink, not
   a test port (§9.8): an untrusted reply dropped and counted on the right
   port, a trusted one passed, ARP and IPv6 unaffected, the count through a
   collect and the alert. **`hardware access-list update default-result
   permit`, measured 2026-11-15** (`docs/fixtures/arista-eos-4.26.14M/
   acl-update-default-result/`): with a test list on the uplink and the
   switch's own pings every 20 ms through it, rewriting a 500-rule list
   lost exactly 10 consecutive pings (about 200 ms) in each of six runs;
   with the knob set, six runs lost none. A 4-rule list's rewrite and a
   1-rule list's bind lost nothing measurable either way. So the knob
   removes the drop. **Its cost**: Arista's EOS manual ("ACLs and Route
   Maps", "Permit All Traffic During ACL Update") says that by default
   "all traffic is blocked on any interface using the ACL" while it is
   modified, and that the knob permits all traffic there instead -- it
   fails open for that window, switch-wide, every list included (the
   guard's drop and a Block rule pass whatever they match until the new
   rules are in the hardware). The manual's platform list does not name
   the 7160; 4.26.14M accepts it and it works. **Not set by the driver**:
   the choice between dropping all traffic on a rewritten interface for
   ~200 ms and letting it all pass for as long is the operator's (Clint's
   register), not a code fact.
2. **The end-to-end guard push** (Rogue DHCP Server Detection on, the guard
   groups this switch gets): not run. Detection stays off site-wide by
   Clint's decision (2026-11-14), so the controller pushes
   `switch.dhcp_snoop.status=disabled` and the driver writes nothing. The
   §9.8 test drove the driver's own `applyACL` with a guard on every VLAN
   instead.
3. **The mode for this switch: `exact`** (the default, unchanged). With
   detection off neither mode writes anything. Today the switch carries two
   links: the uplink, which `edge` exempts, and one 100G server, which
   `edge` would guard, dropping any DHCP server behind it on an unguarded
   VLAN; `exact` guards nothing on these all-VLAN trunks. `edge` becomes
   the right choice when detection is on and the switch has client ports.
4. ~~**IP rules**~~ -- claimed at 32 (§9.4); a rule seen matching traffic
   and more than five lists at once, both done 2026-11-14 (§9.8).
5. ~~**The end-to-end IP rule push**~~ -- done 2026-11-14 (§9.8), which
   found the session-name defect (§9.3).
6. Hardware only: a host on a test port (a rewrite on a port carrying a
   client's traffic, a DHCP client behind a guarded port), an aggregate's
   list on its first member.

### 9.8 The live runs of 2026-11-14 (evening)

Clint, 2026-11-14: nothing on the Arista is production. The tests used the
uplink (Ethernet1, 10GBASE-T) and the switch's own address, every change in
a timed session or made by the deployed bridge, with a ping train from a
LAN host to the switch and to the 100G host behind it. Afterwards the
running and startup configurations held nothing the tests added.

**Storm control, bit 4.** `storm-control <type> level` takes a percent;
0.01 is the lowest it keeps (0.001 is stored as 0, which drops every frame
of the type), about 1 Mb/s on the 10G uplink. 4.26.14M has no packets per
second unit (`storm-control multicast ?` offers only `level`). The LAN's
traffic into the uplink is far below that (86 multicast and 80 broadcast
frames per second, 0.19 Mb/s in all, measured over 30 s): multicast at
0.01 % dropped nothing in 90 s, STP kept the uplink the root port
forwarding, and the deployed bridge removed the hand-made setting on its
next reconcile ("1 of 54 ports changed"), since the controller's port
config has none. Unknown unicast made a storm that reaches this switch
alone: the switch's CPU sent one frame from an unused locally administered
MAC out of the uplink to a LAN host, so the switches upstream learned that
MAC toward the Arista, and the host then sent 1000-byte frames to it at
1000 per second. The Arista had not learned the MAC, so the frames entered
the uplink as unknown unicast: 18669 of 19660 dropped in 20 s. The
deployed bridge's next inform carried bit 4 for port 1 and the controller
raised **"Incoming unknown unicast packets on <switch> Port 1 exceed the
Storm Control threshold."** (`PORT_UNICAST_STORM`, type `PORT_ANOMALIES`,
severity HIGH, 2026-11-14 23:25:59 UTC, the inform's own second; the
setting was committed at 23:24:27 and removed by the bridge at 23:26:01;
`controller-11.0.99/system-log-device-alert-storm-rogue-dhcp.json`); its
reconcile then removed the setting. A second run captured the JSON
(`storm-control-drops/`). Bits 1 and 2 were not made to fire: a broadcast
or multicast storm above 1 Mb/s floods the whole LAN, and the hand-made
setting lasts one cycle. Not shown either: whether storm control on the
uplink would drop BPDUs.

**The guard, bit 64.** The driver's own `applyACL`, from this tree, with a
guard on every VLAN the switch carries trusting one LAN host: in `exact`
mode that guards all 57 interfaces, the uplink included. The lists
programmed (57 port ACL ids, all active, counted), confirmed over a fresh
connection; binding them lost two consecutive 50 ms pings on both streams.
The deployed bridge's next reconcile would remove them, so a second
configuration session pending its timer held it off (a pending session
blocks every other commit: "Cannot commit because another session, ... is
pending commit timer"). From the LAN host, to the switch's own address,
UDP 67 -> 68: five replies from the trusted address and seven forged from a
documentation address. `show ip access-lists DUI_IP_ACL_Ethernet1`: the
permit counted 5, the guard's deny 7
(`show-ip-access-lists-DUI_IP_ACL_Ethernet1-guard-drops.json`); a capture
on the switch's VLAN interface saw the five trusted replies and none of the
seven. With the guard on, the host's ARP entry for the switch was deleted
and re-resolved, and an IPv6 ping to the switch's link-local address
(`ipv6 enable` on Vlan1 for the test, removed after) answered 3 of 3. A
`-collect-once` reported `RogueDHCPDrops` 7 on port 1. Once the holding
session was aborted, the deployed bridge removed all 57 lists. In an
earlier run without the hold, its inform raised **"Rogue DHCP server
detected on <switch> Port 1."** (`ROGUE_DHCP_SERVER_DETECTED`, type
`PORT_ANOMALIES`, 2026-11-15 00:00:07 UTC) and its reconcile removed the
lists; the held run raised it again at 00:06:42 UTC, one inform after its
frames. These three are every alert the tests raised on the Arista. Rogue DHCP Server
Detection stayed off site-wide throughout: the alert follows the inform's
`anomalies` bit alone.

Forged and kernel-built replies both reach the CPU without a guard (line 90
of `default-control-plane-acl` permits `bootpc`); UDP to a port that list
does not name (9) never does. A capture through the CLI's `bash` reaches
the SSH session only when the command ends: read it after that.

**IP rules.** A Block rule (TCP 203.0.113.0/24 -> 198.51.100.0/24 port 9)
scoped to the Arista alone through the v2 `acl-rules` API reached it as
`switch.acl.ip.1.*` 39 s after the save
(`controller-11.0.99/system_cfg-arista-acl.txt`); the deployed bridge
wrote it into all 57 lists in 11 s, and binding them cost one 50 ms ping.
The chip's PortCfg table showed 57 port ACL ids
(`show-platform-xp-acl-portcfg-57-lists.txt`). Deleting the rule pushed the
same config without the group (`system_cfg-arista-noacl.txt`) and the
removal failed on the session name (§9.3); with the completed record
deleted by hand, the next reconcile removed every list. To see a rule
match traffic: the controller refuses a rule within one subnet ("Blocking
traffic in the same subnet ... with IP ACL is not supported, please resort
to MAC ACL instead"), so the rule was Block UDP 198.51.100.0/24 -> the
switch's address port 68, and the frames were forged from 198.51.100.67:
five of five reached the CPU before the rule, none with it, all again after
its removal.

### 9.9 UniFi's client Block (2026-11-15)

The controller's blocked clients (`blocked_sta` and the `block-sta` cmd,
`docs/feature-map.md` §3) cannot go into a MAC ACL here (§9.2: no `mac
access-group` on a switchport). EOS has another way: a static MAC drop
entry, `mac address-table static <mac> vlan <v> drop`. Arista's EOS manual
(the Data Transfer chapter's drop entries) says frames whose source or
destination MAC is the entry's are discarded in its VLAN, unicast addresses
only. The command exists on 4.26.14M; its read-back was captured on
2026-11-15 under a commit timer and the session aborted
(`docs/fixtures/arista-eos-4.26.14M/mac-drop/`): the running config shows
the line as written with the MAC in dotted form, and the MAC table lists the
entry as `static` with no interface (so `macTable` reports no client for it).

- **Built (`block.go`).** One entry per blocked client per VLAN in `show
  vlan`, in the switch-settings batch (`configure` ... `write memory`); the
  controller's list is the switch's, so a drop entry it does not name goes,
  one made by hand included. A client that is the switch's own MAC or its
  gateway is held with a note; a multicast MAC is refused (a drop entry is
  unicast only). A VLAN created in the same apply gets its entries then
  (EnsureVLANs runs first); a VLAN the prune deletes (§12) takes its
  entries out in the prune's own batch, before `no vlan`.
- **Tests.** `block_test.go` (the Arista bridge's own captured setparam with
  two clients): every line, idempotence across a collect, one client
  unblocked, the unknown list left alone, the switch itself held; the read
  back of the captured forms. `replay_arista_net11_test.go`'s record 0 now
  writes the site's one blocked client in each VLAN.
- **Not verified.** No frame with a blocked source has crossed the 7160 (no
  host behind its test ports); the drop by source is the manual's, not
  measured. The deployed bridge has not written one yet.

## 10. The 7160 as a lane-switch parent (2026-11-15)

The `breakout` driver presents a split cage as a five-port switch of its
own (`docs/drivers/breakout.md`); since 2026-11-15 this driver implements
`devicemodel.LaneProvider` (`lanes.go`, the scoped `plan()` in `apply.go`).
The design and what departs from its spec are `breakout.md` §7b; the facts
of the switch it rests on, all from 4.26.14M on 2026-11-15:

- **`channel-group` takes 1..2000**: `channel-group 2000 mode active`
  accepted, 2001, 5402, 999999 "Invalid input". A lane switch's groups are
  `1000 + 10*cage + lag` (cage 54: 1541..1549); the switch's own stay
  below 1000.
- **`monitor session` takes a name**: "1542" and "5403" accepted, with a
  lane as source and another lane of the same cage as destination; the
  running config drops `both`, the default (`monitor session 1542 source
  Ethernet54/1`).
- **A cage's lanes exist in the config whole or split.** `Ethernet54/2-4`
  keep their own `interface` sections (`speed forced 10000full` from an
  earlier lane-speed run) while the cage runs 100G; `show interfaces`
  lists them only while it is split. Splitting with lane 1 alone leaves the
  others at their own speed, errdisabled (speed-misconfigured): the driver
  writes the lane speed to every lane, as before.
- **An `interface` range stops at a warning**: `interface Ethernet54/1-4`
  then `speed forced 25gfull` on the empty cage reached lane 1 only, the
  "Transceiver for interface Et54/1 is not present" warning ending the
  range (`split-cage54-diverged/`). The driver writes one `interface` per
  lane, which carries on past the same warning.
- **RS FEC on a 25G lane**: `error-correction encoding reed-solomon` is
  accepted on the split cage's lanes, and `show interfaces
  error-correction` lists Reed-Solomon and Fire-code as available there
  (cage 50's 25G mode lists Disabled, ReedSolomon and FireCode in `show
  interfaces hardware` too). The driver's `CLAUDE.md` said "fire-code only
  on 25G lanes" until then; what a far end negotiates over a lane is not
  captured.
- **A session pending its commit timer cannot be entered again** ("Cannot
  enter session X, it is in pendingCommitTimer state"); a new session over
  it starts from the running config with the pending changes in it, which
  is how the join batch was checked on top of a split with a lane aggregate
  and a lane mirror.

Captured (scrubbed, one sanitizer run for all four so the MACs agree):
`docs/fixtures/arista-eos-4.26.14M/split-cage54/` (every start-up and poll
command, the cage at 4x25G), `split-cage54-lag/` (lanes 3-4 in
`Port-Channel1541`, session 1542 lane 1 onto lane 2), `split-cage54-flexxg/`
(the switch after the batch the controller's Flex XG aggregate push makes:
lanes 2-4 in 1541 with RS, `Port-Channel1541` Allow All),
`split-cage54-diverged/` (the range that stopped after lane 1). Each was
taken in a `commit timer` session, aborted after; the deployed bridge did
not write to the cage in any window, and the switch was left as found (the
cage at 100G, its lanes' old sections, no session, no `Port-Channel1541`).

Not shown, the cage being empty: a lane with a link, its LLDP neighbour or
MACs, an LACP partner on a lane aggregate, negotiated FEC, traffic on a
lane mirror, and whether the 7160 runs a lane mirror beside a session of
the switch's own. A lane switch was adopted on the Arista on 2026-11-17
(`docs/support-matrix.md`, `breakout`).

## 11. Tests: the fixture transport remembers what it wrote (2026-11-15)

`aristaeos.FixtureTransport` (`fixture.go`, `fixture_state.go`) serves the
captures and, since 2026-11-15, applies every config batch to the replies
the driver reads it back from, as the SONiC `FixtureRunner` does. Until then
it only recorded the batches, so in a replay every reconcile wrote the
capture's missing VLANs and the whole port batch again, and a rule removal
could not be replayed after its addition. Now the replays hold every
reconcile after an applied push to writing nothing (`replayDriver.Quiet`;
the deployed bridge logs "0 of 54 ports changed"), and the Network 11 replay
adds and removes both recorded rules in order (records 27/29, 35/37).

A reply nothing has written to is the capture byte for byte. A write changes
a reply only in forms the switch printed after such a command:

| Written | Read back from | Captured in |
|---|---|---|
| `vlan <list>` | `show vlan` (`VLAN0069`, active), `show ip igmp snooping` (the VLAN, snooping as the switch), the running config's one section of unnamed VLANs (`vlan 69,3000,3977-3978,4000`) | `split-cage54/` (taken after the driver created 69, 4000, 4010), `vlan-prune/forms-0-before` -> `forms-1-created` |
| `no vlan <list>` | gone from `show vlan`, `show ip igmp snooping` and its `vlan` section (a named one's whole, an unnamed one out of the list); an `interface VlanN`, its `no ip igmp snooping vlan N` and `no spanning-tree vlan-id` lines and any port naming it stay | `vlan-prune/forms-1-created` -> `forms-2-deleted`, `vlan-prune/hand` -> `driver` (§12) |
| `shutdown` / `no shutdown` (a port without a link) | `show interfaces` `interfaceStatus` `disabled`, `autoNegotiate` `off`; back as before | `link-counters/show-interfaces-Ethernet2-shutdown.json` |
| `description` | `show interfaces` `description`, as written | `write-forms/` |
| `switchport mode`, `access vlan`, `trunk native vlan`, `trunk allowed vlan` | `show interfaces switchport` (`1-2,8-10,1000`; access keeps the trunk's settings) | `write-forms/` |
| `storm-control <type> level` / `no` | `show storm-control` (hundredths; an interface with no type left is not listed) | `storm-control-all-types/`, `split-cage54/` |
| `speed forced`, `speed auto` | `show interfaces transceiver properties` `adminSpeed` (`1Gbps`/`full` ... `auto`) | `write-forms/`, the poll capture |
| `spanning-tree bpduguard enable`, `portfast`, `bpdufilter enable`, `ip access-group NAME in` | the running config's interface section | the poll capture, `write-forms/`, `show-running-config-dui-acl.json` |
| `error-correction encoding reed-solomon\|fire-code` (additive), `no error-correction encoding <x>`, `no error-correction encoding`, `default error-correction encoding` | the running config's interface section, and the interface's row of `show interfaces error-correction` (its configuration flags; the operating mode where a capture shows it) | `fec-auto/` (§13), `write-forms/` |
| `ip access-list` (`counters per-entry`, `<seq> <rule>`, `no <seq>`), `no ip access-list` | the running config; a port EOS names is shown by name (9 `discard`, 22 `ssh`, 67 `bootps`, 68 `bootpc`, 443 `https`; 1001 kept) | `session-dui-acl-test-ports.txt` -> `show-running-config-dui-acl.json`, `write-forms/` |
| `ntp server`, `logging host` (shown with port 514), `monitor session ... both` (shown without `both`) | the running config | the poll capture, `write-forms/`, `split-cage54-lag/` |
| `channel-group N mode active` (a port without a link) | `show port-channel summary` (`lacp`, `active`, link `down`; the member `lagMember` false, `linkDown` true, a cage lane's with `lacpState`), the member's `forwardingModel` `dataLink` and `Member of Port-ChannelN` in `show interfaces`, `in PoN` in the status table, its `channel-group` line; a new Port-Channel (from a plain trunk member) with `switchport mode trunk`, the member's switchport entry and address | `channel-group-po9/`, `empty-po-leftovers/` -> `empty-po-lag5/`, `split-cage54/` -> `split-cage54-flexxg/` |
| `no channel-group` | the member as before (bridged, its own mode in the status table); the Port-Channel stays, out of the summary once its last member left | `channel-group-po9/`, `empty-po-lag5/` -> `empty-po-lag5-removed/` |
| `interface Port-Channel<n>` (none yet) | a bare one: access, VLAN 1, nothing in the running config | Po4 of `empty-po-leftovers/` (what an ACL unbind left, §4) |
| `no interface Port-Channel<n>` | gone from `show interfaces`, its switchport and status, and the running config; its members out of the group, its binding gone | `empty-po-leftovers/` -> `empty-po-none/`, `channel-group-po9/`, `empty-po-lag5/` -> `empty-po-lag5-removed-fixed/` |
| a list written (`ip access-list`, bound or unbound) | `show ip access-lists <name>`: entries by number with the running config's text, a rule's action and an empty `counterData` (its `ruleFilter` left out: the driver never reads it); `countersEnabled`; `show ip access-lists summary`: the list's inbound interfaces, configured and active, and its length | `session-dui-acl-test-ports.txt` -> `show-ip-access-lists-DUI_IP_ACL_*.json`, `show-ip-access-lists-summary-dui-acl.json`; `mDNS-block` uncounted |
| `ip address A/N` on an interface, `ip route 0.0.0.0/0 G`, `ip name-server vrf default S` (the address move's session) | the interface's `ip address` line and `show interfaces` `primaryIp`; the route and name server lines as written | the poll capture (on Management1) and `empty-po-*` (on Vlan1, after the address was moved there) |
| `ip igmp snooping vlan N` / `no` | `show ip igmp snooping` `igmpSnoopingState`, with `floodingTraffic`, `pruningActive` and `reportFlooding` as every VLAN of that state shows them; the running config's `no ip igmp snooping vlan N` line, for a VLAN that exists or not | `split-cage54/`, `vlan-prune/forms-*` |
| `environment fan-speed override 30` / `no environment fan-speed` | `show system environment cooling` `coolingMode`, `overrideFanSpeed` | `show-system-environment-cooling-override30.json`, `-default-20261114-after-quiet.json` |

A `configure session` is applied at its `commit timer`, kept by `configure
session NAME commit` and reverted by `... abort`. Everything else is recorded
in `FixtureTransport.Unmodelled` and changes no reply, each for want of a
capture:

- a speed that splits or joins a cage (the tests switch `Dir` to a capture
  of the cage after it);
- an aggregate member with a link (LACP would bundle it with a partner,
  which no capture shows), a move from one group straight to another, a
  mode but `active`, a new Port-Channel from a member that is not a plain
  trunk, a member joining a Port-Channel whose VLANs differ from its own;
- a shutdown of a port with a link;
- `ip address dhcp` (the driver declines DHCP anyway);
- STP mode and priority: every capture runs `spanning-tree mode rstp`, none
  shows `spanning-tree priority` or another mode, and no hand test may
  change them on the live switch;
- SNMP communities: no capture has one (the site's SNMP is off; the forms
  were checked only inside an aborted session, 2026-10-31);
- SSH keys: every capture's key line is scrubbed, so how EOS shows a written
  key's comment is not shown (the driver diffs keys by type and value, read
  once at start);
- MTU (the driver writes none). The driver writes no hostname either.

Two field-level gaps inside modelled families: a Port-Channel whose last
member left keeps the address it had (the captures disagree: all zeros in
`channel-group-po9/`, another in `empty-po-lag5-removed/`), and whether an
entry EOS rewrote keeps its count is not captured (a written entry reads
an empty `counterData`, one nothing wrote keeps the reply's). A replay can
require `Unmodelled` empty. Changing `Dir` or an
`Overrides` entry makes the new capture the switch's state for the commands
it serves. `Stateless` gives the old behaviour.

`show running-config interfaces X | json` answers "This is an unconverted
command" on 4.26.14M; only the whole running config has JSON.

The aggregate and ACL models are held to their captures by applying the
same batch to the before-capture and comparing every changed reply with
the after-capture (`fixture_lag_test.go`, `fixture_acl_test.go`). With
them, the lane-aggregate replay runs the parent's and the lane switch's
next cycle on the transport's own state (the parent writes nothing), the
lane undo and the build read back on the next collect, and the ACL replays
read all 57 lists back after the session (until then the read-back logged
a missing fixture for 55 of them).

The first test on it found a driver bug: the admin speed is read from `show
interfaces transceiver properties`, one of the startup commands the
collector re-reads every 30 polls, so after a forced speed every reconcile
for half an hour wrote it again. A batch with a `speed` line now makes the
next collect re-read them (`TestForcedSpeedIsReadBackOnTheNextCollect`).

## 12. A VLAN the controller stops pushing (2026-11-15)

Until 2026-11-15 `EnsureVLANs` only created ("VLANs the switch has and
UniFi does not are left alone"). The `sonic` driver had just started
deleting a VLAN no push names (`docs/drivers/sonic.md` §11.29: the rule,
its reason, the ECS doing the same); this driver now follows the same rule
(`vlan_prune.go`).

### 12.1 What the Arista's push does

Every Arista port is Allow All, so its push names every site network:
`1, 2, 8, 9, 10, 69, 1000, 2000, 3000, 4000, 4010` since 2026-10-04 (the
deployed bridge's reply log since 2026-09-20; 4010 arrived that day when the
network was created). Once, a VLAN left it: the DX010's routed run of
2026-11-15 brought the Inter-VLAN transit, and **the Arista's push named
VLAN 4040 from 17:43:34 to 17:46:34 UTC** (`switch.vlan.13.id=4040`, mode
tagged, and gone from the next push;
`docs/fixtures/controller-11.0.99/replies-arista-transit.ndjson`). The
driver created VLAN 4040 at the first and, only creating, kept it: it was
still on the switch, with the driver's own `no ip igmp snooping vlan 4040`,
on every Allow All trunk (the uplink, cage 53, Port-Channel1). A network
deleted from the site, or a port moved off Allow All while others stay on
it, reaches the push the same way (sonic.md §11.29.1 has the DX010's
captures of each); neither has happened on the Arista.

### 12.2 What EOS does (4.26.14M, captured by hand 2026-11-15, `vlan-prune/forms-*`)

With two spare VLANs (3977, 3978: no port, no site network), an SVI on one,
IGMP snooping off on both and `no spanning-tree vlan-id` on one:

- `no vlan 3977,3978` deletes **silently, whatever still names the VLAN**:
  `interface Vlan3977` stays (`unassigned`, `down`, `lowerlayerdown`), the
  `no ip igmp snooping vlan N` lines stay, `no spanning-tree vlan-id
  1000,2000,3978` stays. The range form (`no vlan 3978-3979`) works too
  (the live run below).
- `ip igmp snooping vlan N` and `default ip igmp snooping vlan N` both
  clear the line for a VLAN that no longer exists.
- The running config keeps a named VLAN in a section of its own (`vlan 2`
  / `name kids`) and folds the unnamed ones into one list (`vlan
  69,3000,3977-3978,4000,4010,4040`). `vlan N` / `trunk group X` is taken.
- On an Allow All trunk (`switchport trunk allowed vlan all`) a new VLAN is
  carried at once and a deleted one is gone: Allow All names no VLAN, it
  carries what the switch has.

### 12.3 Which VLANs the driver made

There is no record, and none is kept: as on sonic, a record would keep for
ever every VLAN made before it (sonic.md §11.29.4). EOS shows no difference
between a VLAN the driver made and one made by hand (the driver writes
`vlan <list>` with no name; a hand-made one may have a name or not). So the
rule is the push's list, and what keeps a VLAN is what UniFi cannot
express, not who made it.

### 12.4 The rule

**After the port batch, a VLAN no push names is deleted**, in one batch:
the driver's `ip igmp snooping vlan N` for each that has `no ip igmp
snooping vlan N`, then `no vlan <list>`, then `write memory`. **Kept**,
whatever the push says:

- VLAN 1, and the VLAN of the management interface (the one carrying the
  address the bridge dials);
- a dynamic VLAN (`show vlan`'s `dynamic`: EOS's own);
- every VLAN the device's push names, and every VLAN an attached lane
  switch's push names (`EnsureLaneVLANs`, `devicemodel.LaneVLANController`:
  the lane switch's list is kept apart and no longer replaces the
  device's);
- a VLAN that still holds what the driver did not take out of it, noted
  once each: an `interface VlanN` (an SVI, with or without an address); a
  line in its `vlan` section other than `name` (a trunk group, a state);
  an interface that names it explicitly once the port batch has run (an
  access or native VLAN, or an allowed list, on a port outside
  `control.ports`, a lane a lane switch owns, a Port-Channel made by hand).
  A name alone does not keep a VLAN.

The hand-made `no spanning-tree vlan-id 1000,2000` (two DMZ networks, from
before the bridge) is left as written: UniFi cannot express it, and it is
inert while the VLAN is gone.

**Never from a list the run has not been given:** the prune needs this run's
`EnsureVLANs` (the device's push) and the push of every attached lane
switch; a held first push never reaches `EnsureVLANs`. It runs only with
ports to write (`control.ports: off` writes no VLAN either). The first-push
hold counts ports: a VLAN with no member is no port change, and on EOS
deleting a VLAN changes no Allow All trunk's configuration, only what it
carries, so the hold never waits on it.

The DHCP guard's per-port decision follows the VLANs a port carries (§9.2),
and an Allow All trunk carries the switch's VLANs: it is derived again at
the next cycle's switch-wide apply, after the delete.

### 12.5 What a deploy deletes on the live switch

**VLAN 4040** (and the driver's `no ip igmp snooping vlan 4040`), by the
rule's main case: a VLAN no push names and nothing holds. It is the
Inter-VLAN transit of the DX010's 2026-11-15 routed run, which the deployed
build created and could not remove. Read from the live switch with the
driver's own plan (a dry run on the 17:46 push in force, 2026-11-15 22:13
UTC): `[4040]`, no note, the port plan empty. Every other VLAN on the switch
is a site network the push names. 4040 leaves every Allow All trunk (the
uplink, cage 53 and Port-Channel1 to the DX010), where it has carried
nothing since the transit went.

### 12.6 Live (2026-11-15 22:22-22:27 UTC, under the Arista lock)

The driver from this branch over SSH (a test harness, not committed), the
deployed bridge running. By hand first: VLANs 3977 (with `interface
Vlan3977`), 3978 (`name dui-prune-test`, IGMP snooping off), 3979 (bare) and
3980 (`trunk group dui-prune-test`), captured as `vlan-prune/hand`. The
driver, given the push's list plus 4040 (so the switch could be left as
found), with the ports as they were: one batch, `ip igmp snooping vlan 3978
| no vlan 3978-3979 | write memory`, and a note each for 3977 (its SVI) and
3980 (its trunk group); captured as `vlan-prune/driver`. A fresh collect and
the same again wrote nothing. Restored by hand (`no interface Vlan3977`, `no
vlan 3977,3980`, `write memory`): `show vlan`, `show ip igmp snooping`,
`show ip interface brief`, `show interfaces switchport` and the running
config identical to before the test, `show running-config diffs` empty.

### 12.7 Tests

`vlan_prune_test.go`: the live run on `vlan-prune/hand`, read back as
`vlan-prune/driver` (`show vlan`, `show ip igmp snooping`, the running
config) and quiet after; the push in force alone deleting 4040 too; nothing
before a push, with no ports, or without VLAN 1 in the list; a port outside
the written set keeping a VLAN it names until it is written again (the
member goes in the port batch, the VLAN in the next); nothing until an
attached lane switch has given its list, then its VLANs kept and its list
apart from the device's; the transport's `no vlan` and IGMP forms held to
`forms-*`. `TestReplayAristaTransitVLAN` replays the 17:43-17:50 reply log
over `vlan-prune/driver`: the second push deletes 4040 and its IGMP line,
nothing else. The Network 11 replay's first record now also deletes VLAN 3,
which the 2026-09 poll capture's switch had and no push names.

Not run live: a VLAN kept because a port outside `control.ports` or a lane
switch's lane names it (both fixture-tested), and a site network deleted
from the controller (none was; the transit's push is the captured case).

## 13. FEC on auto follows the standard (2026-11-17)

Until 2026-11-17 the driver wrote a FEC only when the controller pushed
one and left EOS's default otherwise. It now chooses on auto, from the
table the `sonic` driver uses (`internal/fecpolicy`;
[`docs/fec-by-standard.md`](../fec-by-standard.md) §4 prints it, §1 has
its sources). Code: `fec.go`. Captures:
`docs/fixtures/arista-eos-4.26.14M/fec-auto/` (its README says how each
was taken).

### 13.1 What EOS 4.26.14M reports and how the command behaves

`show interfaces error-correction` has, per interface, the configured
encodings, the available ones and the operating one (JSON:
`fecEncodingConfig*`, `fecEncoding*Available`, `errCorrEncodingStatus`).
On the 7160 a 25G lane with a cable lists Reed-Solomon and Fire-code, a
100G cage Reed-Solomon; "disabled" is not in that list but `show
interfaces hardware` gives it at every speed of a cage with a module.

`error-correction encoding <reed-solomon|fire-code>` **is additive**
(captured in a configuration session that was aborted, and on a linkless
25G lane under a commit timer that was aborted):

| Written | Running config after | Operating (the lane) |
|---|---|---|
| `error-correction encoding fire-code` | that line | Fire-code |
| then `error-correction encoding reed-solomon` | both lines | Reed-Solomon |
| `no error-correction encoding reed-solomon` | the other line stays; the last one out leaves nothing (the default) | -- |
| `no error-correction encoding` | that line alone, whatever was there | Disabled |
| an encoding over `no error-correction encoding` | the encoding alone | that encoding |
| `default error-correction encoding` | nothing | EOS's default for the module and speed |

So a second encoding does not replace the first. Before this change a
pushed Fire-code on a port with Reed-Solomon configured left both lines
(and the lane on Reed-Solomon), and the driver read the pair back as
whichever line Go's map gave first. Now a pushed FEC ends with exactly
that mode: the wanted encoding is added first and the other taken out
with `no error-correction encoding <other>`, so the interface passes
through no third mode; a pushed "disabled" is the bare `no`, as before
(and still nothing when nothing is configured). With two lines the
configured FEC reads as Reed-Solomon, what the lane ran.

EOS's own defaults already follow the standard for every module in the
switch (`show interfaces hardware`: a CA-25G-S cable's lane `fire-code(25G(default))`,
a CWDM4's and a CR4's 100G `reed-solomon(...100G(default))`).

### 13.2 Naming the module

EOS's media type does not say a copper assembly's 25G class: it prints
`100GBASE-CR4` for the CA-25G-S breakout cable in cage 50 and for the
CA-25G-L cables in cages 51 to 53 alike. `show interfaces transceiver
eeprom` does (it exists on 4.26.14M, with JSON): its `Compliance` field
has the SFF-8636 Ethernet compliance byte and the SFF-8024 extended
specification compliance code as numbers.

| Source | Value | Medium | Evidence |
|---|---|---|---|
| EEPROM, extended code | 6 | 100G CWDM4 | captured, cage 49 (`100G CWDM4`) |
| EEPROM, extended code | 12 | copper CA-25G-S | captured, cage 50 (`25GBASE-CR CA-S`) |
| EEPROM, extended code | 11 | copper CA-25G-L / 100GBASE-CR4 | captured, cages 51-53 (`100GBASE-CR4 or 25GBASE-CR CA-L`) |
| EEPROM, extended code | 1, 2, 3, 4, 7, 8, 13, 24, 25, 32, 33 | as SFF-8024 names them (`fecpolicy.FromSFF8024`) | the code numbers are the standard's (SFF-8024 Table 4-4; sonic-platform-common's `sff8024.py` lists the same); no module with one of them has been in this switch |
| EEPROM, Ethernet byte without "Extended", bit 3 | 40GBASE-CR4 | 40G copper | the field's `possibleValues` in the capture gives the bit order; no such module has been in this switch |
| EEPROM, Ethernet byte, any other bit | a 40G or 10G optic | a module with no 25G-a-lane rating | the same |
| media type (when the EEPROM gave nothing) | `100GBASE-CWDM4` | 100G CWDM4 | every capture's cage 49 |
| media type (when the EEPROM gave nothing) | `100GBASE-CR4` | 100GBASE-CR4 copper, 25G class not known: RS at 100G, no answer on a 25G or 50G lane | every capture's copper cages |
| any other media type | | no opinion, with a note | not mapped: no capture shows another string |

The EEPROM read is one command beside the startup commands (at start,
every 30 polls, after a written speed, and at the collect after the
modules seated change). It is **not** one of the commands `Start` fails
on: the reply is 340 kB, the older capture sets have none, and losing it
costs only the cable's class. A failure is logged once and the media type
speaks alone. A module swapped between two reads is noticed by its serial
and media type; until the next read only the media type is used.

### 13.3 The rule on auto

For a port the controller pushes no FEC for, with a module seated, per
interface (a split cage's lanes each on their own):

1. The medium (§13.2) and the port's speed give the permitted modes; the
   choice is the first of them the interface lists as available (plus
   "disabled"). No answer, or none available: nothing written, a note.
2. Nothing is written when the configuration is exactly the choice, or
   when nothing is configured and the interface already runs the choice
   (EOS's default got there: the port is on the preferred mode).
3. Otherwise the commands that leave exactly the choice configured,
   whether the port has link or not: auto always means the preferred mode
   (Clint, 2026-11-17: "Rewrite it to the preferred mode."). That corrects
   a hand-set encoding other than the choice, a second encoding left
   beside the first, and a port whose EOS default is another mode. Both
   ends of a link must run one FEC, so a rewrite drops a link whose far
   end stays on the other mode; a FEC set in UniFi overrides auto and
   holds such a link. (The first build of the day left a linked port on
   any mode the standard permits; removed the same day.)
4. A port whose speed the same batch changes is left for the next cycle:
   what the interface offers is read at the new speed.

These writes are the driver's own. `PlanPorts` and `PlanLanes` plan
without them (`planScope.controllerOnly`), so the first-push hold never
waits on a write no controller setting can match. A lane switch's lanes
take the same choice through the lane plan, from the cage's module.

### 13.4 Tests

`fec_test.go`, on `fec-auto/`: the switch as captured needs no FEC write
and logs no note, for the device and for cage 50's lanes; each hand-set
state of Ethernet50/4 (`none`, `rs`, both, `fc`) ends on Fire-code alone,
written to that lane only, uncounted by `PlanPorts`, and a reconcile
before and after the next collect writes nothing; the same through
`ApplyLanes`; a pushed Fire-code over a configured Reed-Solomon takes the
other out and is counted by `PlanLanes`; `fecPlan` by medium against the
captured rows (CA-25G-L and a 25G LR optic on a lane get RS, which this
switch's lanes offer; CA-25G-N none; a linked 1e-12 cable on the
default's RS rewritten to none; a linked CA-25G-L cable on the default's
RS left, being on the preferred mode; a linked LR4 on RS corrected; no codes and a CR4 on a lane, or an unknown
media type, a note). The fixture transport models the command as captured
(§11): additive lines, `no ... <x>`, the bare `no`, `default`, the status
row's flags, and the operating mode where a capture shows it (any other
case is recorded as unmodelled).

### 13.5 Verified, and not

**Live, read-only and by hand (2026-11-17):** the three reads, the
command's semantics in an aborted session on the empty cage 54, and four
committed states of the linkless Ethernet50/4 under a commit timer that
was aborted (the lane back at its default, no session left, `show
running-config diffs` empty).

**Live through the deployed bridge (2026-11-17, the first build):** the
EEPROM read over eAPI, and no FEC command on the switch as it is.

**Not run live:** the driver's own write on the Arista. Against the
capture of the switch as it is, the rule writes nothing: every populated
cage already runs the preferred mode. A link's behaviour with a far end
after a rewrite and a module with any code but 6, 11 and 12 are
fixture-tested or not exercised.

## 14. Speed "auto" follows the module (2026-11-17)

Until 2026-11-17 the driver wrote no speed on an optical port the
controller left on auto. It now takes the layout the module calls for,
from the table the `sonic` driver uses (`internal/modulelayout`;
[`docs/module-layout.md`](../module-layout.md) §1 is the table, keyed by
the module's SFF-8636 codes). Code: `layout.go`, wired into `plan` in
`apply.go`. Captures:
`docs/fixtures/arista-eos-4.26.14M/module-layout-20261117/` (its README
says how each state was reached).

### 14.1 What EOS 4.26.14M does with a cage's speed

Captured on cage 50 (a CA-25G-S breakout cable, no far end) in one sitting
per state:

| Written on the cage | What EOS then shows |
|---|---|
| `speed forced 100gfull` on lane 1 of a 4x25G split | one interface, Ethernet50/1, adminSpeed `100Gbps` |
| `no speed` on that lane | still one interface; the speed line gone, adminSpeed **`100Gbps`** (not `auto`) |
| `speed forced 25gfull` on lane 1 of the joined cage | four lanes at 25G |
| `speed forced 10gfull` on every lane | four lanes at 10G |
| `speed forced 50gfull` on lane 1 of a 4x25G split | /2 goes; /3 and /4 stay at 25G and are **errdisabled `speed-misconfigured`** |
| then `speed forced 50gfull` on /3 | two interfaces, /1 and /3, at 50G (the hidden /2 and /4 keep their `speed forced 25gfull` lines in the running config) |

So a 2x50G cage needs 50G on /1 **and** /3, and the fold reads it as two
ports at 50G. A QSFP28 cage with no speed line is one port at 100G.

### 14.2 The rule on auto

For a QSFP28 cage the controller pushes no speed for, with a module seated
that the table knows:

- the current layout is the cage's lane count at its lanes' admin speed,
  read from `show interfaces transceiver properties` per lane (lanes at
  different speeds match nothing). The fold's `LanesDiverge` is not used:
  lanes whose VLANs differ set it too, and the base capture's split cage 50
  has exactly that;
- a layout the module runs stays: nothing is written;
- otherwise the cage takes the module's native layout as a forced speed: a
  different port count is a split or join on lane 1, the same port count a
  lane speed on every lane. The batch sets `c.refresh`, so the next collect
  re-reads the admin speeds and the EEPROM codes, as after any written
  speed;
- a cage with a lane switch attached: the module decides the port count
  only (the lanes' speeds are not the module rule's to change); a join
  dissolves the lane switch's aggregates and mirror sessions first
  (`dissolveLanes`);
- refused with a note: a cage in an aggregate (now or in the push) or in a
  mirror session as source or destination;
- no module, or one the table does not know (noted once): nothing, as
  before. An optical port is never set to auto speed.

The module is its EEPROM codes (`show interfaces transceiver eeprom`, read
for the FEC rule, §13.2). Stale or unread codes fall back to the media
type: `100GBASE-CWDM4` is code 6, `100GBASE-CR4` code 11 (the class that
runs every copper layout, so a stale read never splits or joins a copper
cage).

These are the driver's own writes: `PlanPorts` and `PlanLanes` plan
without them entirely, so the first-push hold and the fresh-port
withholding never wait on them. `PlanLayout` (`devicemodel.LayoutPlanner`)
reports the cages whose lane count a batch changes, the rule's and a pushed
speed's alike, so the loop does not take a cage the apply split for a new
port. The FEC rule (§13.3) sees the module's speed as a pushed one: on a
cage whose speed the batch changes it writes nothing that cycle.

### 14.3 Tests

`layout_test.go`, over the six states and `fec-auto/`: the switch as
`fec-auto/` captured it writes no speed (device plan, lane plan,
`PlanLayout`, no note); the joined cage is split on lane 1 with nothing
else written, `PlanPorts` empty and `PlanLayout` [50], a second apply
writes nothing and, against the capture after the split, neither does the
next cycle, and the cage is among `SplitCages` (the automatic lane switch's
watcher); no speed line splits the same way; 10G lanes take 25G on every
lane with the read-back modelled and a reconcile writing nothing; 2x50G
stays; 50G on lane 1 alone goes back to 25G on lane 1; the aggregate and
both mirror refusals; the owned cage keeping its four lanes; stale codes
keeping the joined copper cage joined; a pushed split counted by both
`PlanLayout` and `PlanPorts`. The package's own test holds the table
(`internal/modulelayout`), and the `sonic` driver reads the same table
with its tests unchanged.

### 14.4 Verified, and not

**Live (2026-11-17, under the Arista test lock, cage 50 only):** a test
build of the driver from the Mac over SSH (a harness in the package, not
committed: `Start`, `Collect`, the plans, then `ApplyPorts` for port 50
alone), against the production bridge's own push for port 50 (no speed).
On the switch as found the plans were empty. Joined by hand: `PlanPorts`
empty, `PlanLayout` [50], the plan `speed forced 25gfull` on Ethernet50/1;
applied, the cage came back as four 25G lanes and the next plan was empty.
Every lane at 10G by hand: the rule wrote 25G to all four, and the next
plan was empty. 2x50G: nothing planned. The cage was left as found
(running config of its four interfaces identical, `write memory`, `show
running-config diffs` empty, nothing errdisabled).

What the deployed bridge did meanwhile: two of its collects timed out
while the harness was reading (recovered at the next); while the cage was
joined, the automatic lane switch `arista-cage50` (pending in the
controller, never adopted) failed its collects ("cage 50 is not split")
and withheld its informs, and it answered again after the rule's split.
Its controller record stayed pending throughout.

**Not run live:** the rule through the deployed bridge (the deploy comes
after this merge); a join by the rule (no module on the switch needs one:
the only seated modules run their cages' layouts); the owned-cage join and
its dissolve; a split from 2x50G to 4x25G for an SR4/PSM4/AOC module
(lane 1 alone is written: what EOS does with /3 then is not captured); a
module with any code but 6, 11 and 12.

## Changes from the 2026-12-28 review

- **A user holds one SSH key.** EOS 4.26.14M takes `username U ssh-key
  secondary <key>` and then reads "secondary" as part of the key: it replaces
  the first key and leaves a line sshd cannot use (seen on the switch,
  2026-12-28). The bridge installs one of the controller's keys (the one that
  is there already, else the first), logs the others, and removes a key the
  controller no longer lists, the last one included.
- `options.tls_verify: "true"` checks the certificate of an `https://` eAPI
  URL (off by default: a switch's own is self-signed). `options.ssh_key` and
  `options.known_hosts` are honoured, as in every SSH driver.
- A port pushed with no native VLAN keeps the one it has: the driver has no
  EOS form for "none", and VLAN 1 is not what the push asked for.
- A mirror session made by hand keeps its number; one the bridge replaces is
  removed under the number the running configuration shows.
- Not fixed: a port's own settings (edge, BPDU guard, storm control,
  isolation, FEC) are read from lane 1 of a split cage alone, so a lane 2-4
  that differs is not corrected.
