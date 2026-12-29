# apc-ups — APC Smart-UPS over its SmartConnect port

Presents an APC Smart-UPS to the controller as a UniFi UPS: charge, runtime,
load, real and apparent power, voltages, battery temperature, on-battery and
low-battery state — read over **Modbus TCP from the unit's own SmartConnect
Ethernet port**. No network management card, no serial cable, no USB.

Written against an **SMTL1500RM3UC** (1350 W / 1440 VA, lithium-ion, UPS ID
1026, firmware UPS 15.5). Fixtures in `docs/fixtures/apc-smtl-15.5`.

## 1. Why Modbus on the SmartConnect port

The green SmartConnect jack is documented by Schneider as cloud-only with no
local interface, and for management that is true (80/443/22/23 are all
refused). But the unit's firmware release notes for this exact ID and SKU
record, at UPS 01.3: *"Added support for Modbus over TCP on SmartConnect
port."* Enabled at the display, port 502 serves the full Smart-UPS Modbus
register map — the same one an NMC would serve — from an address the unit
already has on the LAN.

The other local paths were all ruled out or beaten on cost: USB HID (what a
NAS-hosted NUT reads) exposes only charge, runtime and battery voltage on
post-2010 APCs — the load and electrical data moved to Modbus; Modbus over
USB needs a patched libmodbus; serial Modbus needs the 940-0625A cable and a
dongle; a management card costs money and gives the same registers over TCP.

## 2. Enable it on the unit

Modbus ships disabled. On the LCD: **Configuration → Menu Type → Advanced**,
then **Configuration → Modbus → Enable**. Until it is enabled the port
answers 502 with a connection *refused* (a live stack, nothing listening),
which is how to tell "disabled" from "unreachable".

## 3. What is read

Four holding-register blocks per cycle, on one persistent connection — the
same four NUT's `apc_modbus` driver reads, because the map is sparse and a
read straddling an undefined address is refused:

| Block | Holds |
|---|---|
| 0–26 | status bitfield (online, on battery, bypass, off, fault, test, ECO, overload), transfer cause, outlet-group states, shutdown-imminent, calibration |
| 128–171 | runtime, charge, battery V and °C, load %, apparent %, output A/V/Hz, input status (boost/trim), input V, efficiency |
| 516–635 | firmware, model, serial, nameplate W and VA, which outlet groups exist, their names |
| 1026–1073 | transfer thresholds, shutdown/start/reboot delays, the outlet groups' load-shed settings |

Values are fixed-point (`value × 2^bits`); real watts are load % of the
nameplate rating. Every measurement carries a "was it measured" flag so an
input the unit reports as not applicable (`0xffff`) or an efficiency it
reports as a reason code is omitted from the payload rather than sent as 0.

## 4. What is claimed, and what is not

The controller runs its battery pipeline for any device that sends
`vbms_table`; the model's own flags do the rest. The payload sends:

- `vbms_table.is_battery_mode` — the AC-lost signal.
- `vbms_table.battpool` — `batteryLevel`, `timeToRemain`, `ischarging`,
  `device_total_power_budget` / `_output`, output V/A, input V, power
  factor, with the spellings the controller reads (they are mixed-case and
  the controller republishes them under other names — a device using those
  reports nothing it will read).
- `bms_run_anomaly` — battery-low from the unit's shutdown-imminent signal;
  the overload bits from the overload the power-event tracker holds (§15).
- `smart_power_caps` bit 1, the NUT server (§12), which every UPS claims:
  without it the UI cannot save the device's settings. No beeper, EPO or
  AC-recovery control is claimed, because none is honoured.

- `outlet_table`, `outlet_enabled`, `hw_caps` bit 128 -- the unit's outlet
  groups as outlets (§6b), in the rack-PDU row encoding a real controller
  has been seen to parse.

**Not claimed:** temperature as a chassis sensor (the unit measures its
battery), a replace-battery flag (see the CLAUDE.md note on NUT's status
code), `smart_power_caps` bits (no beeper/EPO/AC-recovery control is
honoured). No `battery_table` rows: every public capture has that array
empty.

**Control** is limited to switching and power-cycling the switched outlet
group (§11). It is on unless `control.outlets: "off"` says otherwise.

## 5. Configuration

```yaml
devices:
  - name: ups
    driver: apc-ups
    url: ups.example.net         # the gateway's DNS name for the unit's DHCP lease (or its address; :502 implied)
    auth: none                   # the port has no credentials; without this a url is rejected
    model: USWDA25               # UPS 2U; "auto" ranks by port layout and will not pick a UPS
    options:
      mac: 02:00:00:00:00:02     # the SmartConnect port's MAC (Modbus does not expose it)
      # netmask: 255.255.255.0   # overrides: by default the controller's network list gives the mask and
      # gateway: 192.0.2.1       # gateway, and the bridge's neighbour table the gateway's L2 MAC (§14)
      # gateway_mac: 02:00:00:00:00:fe
      # shed_on_battery_after: 30s  # hold every switched group to "shed after 30 s on battery" (written to the unit at start if it differs)
      # low_runtime: 2m           # power-event log: runtime below this is low_battery (§13); the unit's own warning counts too
      # load_alarm_w: 1200        # power-event log and controller alarm: output at or above this is overload (default: the rating)
      # load_clear_w: 1140        # ... which clears only below this (default: 5 % under load_alarm_w)
      # load_alarm_after: 5m      # ... once the load has held over it this long (default 0); the unit's own overload flag is never delayed
      # load_clear_after: 10m     # ... and clears once it has held under load_clear_w this long (default 0: two polls) (§15)
      # unit_id: 1
      # timeout: 3s
    # control:
    #   outlets: "off"            # default: the switched group (row 2) follows the controller
```

No username or password: the port has none. `mac` is worth setting to the
port's real address so the controller sees one device rather than a device
and a separate client — but note §7. `netmask` and `gateway_mac` are what
the controller places a device in a network by (the reachability fields a
real device reports beside `connect_request_ip`). Modbus carries no IP
configuration, so they come from the controller's network list and the
bridge's neighbour table, and the options override them (§14).

## 6. Model claimed

**`USPDA2B` ("UPS 2U Pro", `type: usp`) since 2026-09-26 evening.** It was
first adopted as `USWDA25` ("UPS 2U", `type: usw`, the ordinary switch
inform path), then re-adopted as the 2U Pro for one reason: **Safe Shutdown
Pairing offers a UDM-class console only for the 2U Pro**, and Clint's
gateway and core switches all hang off this unit. What the switch cost and
proved, in one re-adoption (forget, clear state, adopt by MAC, ~2.5 min):

- `usp` is the controller's *power path*; no bridged device had informed as
  it before. The controller accepted the inform, stored `vbms_table`,
  `outlet_table`, `outlet_overrides`, `outlet_enabled`, `hw_caps` and
  `smart_power_caps` as sent, placed the device on its switch port in 40 s
  and set the hostname. Two switch-path keys are **not** stored on this
  path: `total_max_power` and `power_source` (the budget still reaches the
  UI through `battpool.device_total_power_budget`).
- The pinned catalogue (unifi-emu v0.5.5) labels the 2U Pro `usw`;
  Ubiquiti's fingerprint DB says `usp` and the controller resolves the
  family from the model string, so `internal/device/descriptor.go`
  corrects the wire type for `USPDA2B/2C` (`wireType`).
- The record **rejects `port_overrides`** with `api.err.Invalid`, so the
  provisioner sends the name only on this path (`unifiapi.Client.PowerPath`,
  set from the descriptor type). Outlet overrides are accepted.
- The 2U Pro claims per-outlet metering the unit cannot do; the rows are
  reported without the meter bit, so the UI reads `relay_state` for the
  picture rather than `outlet_power` (§6b). The update badge offered
  `1.6.1.4933` and was accepted per the rule (`firmware_base: 15.5` kept).
- The picture is eight individual cells (§6b), which is strictly better
  than the 2U's two multi-cells: Group 1 gets its own cell.

`USWDA25` remains a valid claim (`model:` in the config); switching back is
the same re-adoption. The rest of this section is the 2U's story, kept
because it explains the row layout, which did not change.

## 6b. The outlet picture, and why it cannot show two

The controller draws a device's outlet slots from its own hardware profile
for the claimed model, not from what the device reports -- the way it draws
port count from the profile. The PDU work established this live: slots the
device did not report were still drawn, at the controller's defaults, "four
outlets that look enabled and switchable but are not there at all"
(`internal/device/tables.go`). So a UPS 2U shows eight slots however many rows
are sent, and no UniFi power model has two outlets to borrow a picture from
(Tower 10, 2U 8, 2U Pro 8/9, PDUs 20/24, strip 6+1, plug 1 -- and the plug
runs the access-point path).

What is controllable is what each slot *says*. The unit has two outlet
groups, not two outlets: `Unswitched Group` (Main, always on with the output)
and `Outlet Group 1` (one relay for its whole bank; sockets are not
individually switchable -- the command register addresses groups only). When
outlet control is wired, the proposed shape is two real rows for the two
groups plus explicit placeholders for the six slots the unit does not have
(present-but-off, no relay -- the PDU's pattern), so nothing phantom looks
switchable. Group 1 is never mapped onto the profile's surge slots: those are
drawn as non-battery, and every outlet on this unit is battery-backed.

**Answered at adoption (2026-09-26): the eight profile slots are drawn
regardless.** With no `outlet_table` sent and `hw_caps` 0, the device page
still showed the UPS 2U graphic and every outlet rendered green/enabled; the
controller planted an empty `outlet_table` and `outlet_enabled: true` on
the record itself. So the picture is always eight, and the rows now make it
say the true thing: **row 1** is the Main group (on whenever the output is,
no relay bit, never commanded), **row 2** is Outlet Group 1 (its relay), and
**rows 3-8** are the slots the unit does not have -- present, off, no relay
-- so nothing phantom is offered. Group 1 is never mapped onto the profile's
surge slots. Row shape is the rack-PDU encoding (small `outlet_caps` beside
`outlet_type`), the form a real controller has been seen to parse for this
bridge; the battery-backed models' class-bit form has no capture behind it.

**How the picture is drawn (Network 10.6.106, the adopted UPS 2U's panel,
2026-09-26 evening).** Seen live: the colours follow outlets 1 and 5 (the
consequences below), and the placeholders' reported `false` showed as
`true` until their overrides were set. Not captured: the surge cells'
battery-mode dimming and the metered models' `outlet_power` rule. The
UPS 2U's diagram is two rows, `01-02-03-04 __ 12 13` and `05-06-07-08 __
__ 11` (12/13 the surge in/out RJ45s, 11 the LAN port). A hyphenated entry
is one *multi-cell*: its four sub-outlets are all rendered from the **same**
data, the first outlet's, with tooltips and clicks disabled on the sub-cells.
So the top row's colour is outlet **1**'s `relay_state` and the bottom
row's is outlet **5**'s; outlets 2-4 and 6-8 are never consulted for the
picture. A cell is active (green) when `relay_state` is true, the device
is online and, for a surge cell, the UPS is not on battery (surge cells dim
in battery mode); a non-metered model reads `relay_state`, a metered one
reads `outlet_power > 0`. The row data is `outlet_table[i]` merged with
`outlet_overrides[i]`, override on top -- and the controller's stored
table already carries the override's `relay_state`, which is why our
reported `false` on the placeholders showed as `true` until the overrides
were set.

Consequences: (1) the provisioner now seeds the placeholders' overrides
off (`device.PlaceholderOutlets` → `unifiapi.SeedOutletOverrides`, on the
adoption handshake and every provision, idempotent), which turned the
bottom row grey "Not Powered" live; the resulting `system_cfg` carried
`outlet.3..8.relay_state=false` and the loop applied it as `0 of 1 outlets
changed` -- rows outside `control.outlets` are never considered. (2) The
top row stays green because it is row 1, the Main group, on. (3) Group 1
(row 2) is **invisible in the picture** at index 2. Mapping it to index 5
instead would make the bottom row follow its relay -- at the price of the
surge-cell rule dimming that row whenever the UPS runs on battery, which
on this unit would read "Not Powered" over a live bank. Not done; Clint's
call. (4) **The UPS 2U has no outlet editor in this Network version**: its
panel tabs are Overview (the picture), Insights and Settings; the PDU's
middle tab is Outlets. Multi-cells do not open one on click. So nothing in
the UI can switch a UPS 2U outlet; the control path that exists is the
API -- `PUT rest/device/<_id> {"outlet_overrides": [...]}` with a
`relay_state`, which the controller pushes as `outlet.<n>.relay_state` in
`system_cfg` and the loop applies (row 2 only, with the first-push hold).

**The 2U Pro's picture is different, and better for this unit** (Ubiquiti's
fingerprint DB, `USPDA2B`): `01 02 03 __ 04 __ 10 11` / `05 06 07 __ 08 __
09 __` -- eight *individual* cells, every outlet in both the `standard` and
the `surge` list (battery-backed with surge), 09 the LAN port, 10/11 surge
in/out. Each cell reads its own row (`outlet_table[i]` merged with the
override), so row 1 (Main) and row 2 (Group 1) each colour their own cell
and the six seeded placeholders draw "Not Powered". Single cells are
clickable (`subPanel: OUTLETS`), where the 2U's multi-cells were not.
**Checked live as the 2U Pro (2026-09-26 21:50 MDT):** the picture draws
cells 1 and 2 green (Main, Group 1) and 3-8 "Not Powered"; every cell
carries the battery-backed icon (the 2U Pro lists all eight as standard
*and* surge). The panel's middle tab is now **Outlets** (it was Insights on
the 2U): eight rows, `Power (W) -` throughout (no meter bit claimed), and
clicking row 2 opens the same editor the PDU has -- Link Device, Name,
**Power Cycle**, Outlet **Active / Disabled**, Power Cycle on Internet Loss,
Apply / Cancel. Cancelled without applying; that is the UI path for the
Group 1 relay, and the loop's first-push hold stands behind it. The
picture's tooltip shows "Cycle Enabled ✗" on every row: that is the
editor's *Power Cycle on Internet Loss* flag (`cycle_enabled`), off by
default on a real USP-PDU-Pro's rows too, and not something the bridge
claims -- it would mean the device cycling a group when the internet
drops. **Safe
Shutdown Pairing** lists the gateway as "Click to Pair"; clicking it asks
for the console owner's UniFi OS credentials in the panel ("To pair the
<console>, please enter the owner's credentials"), so pairing is the
operator's own step, not the bridge's. **Paired 2026-09-27.** What that
did: nothing on the wire to the UPS and nothing new on either Network
device record; the console's row in the device list gained a badge, "Power
Protected by <UPS name>". The shutdown threshold is not in the UPS's
Network settings (they stay NUT Server + Manage), so it lives on the UniFi
OS side of the console. Whatever it is set to, it has to sit under the
runtime the UPS reports (`timeToRemain`, seconds; ~6 min for this unit at
80 % load) or the console is told to shut down almost as soon as mains
drops -- and the shed of the expendable group (§11) buys the console more
runtime, not less. `is_battery_mode` has never been observed true live (no
outage yet); the unit's self-test would exercise it without tripping a
30 s shed or a sane threshold.

## 7. Addressing: dial the lease's DNS name, and the address follows

Adopting a device deletes its UniFi client record and any fixed-IP
reservation on it (the rack PDU lost its address this way the morning after;
so did this unit). Nothing can push an address onto the UPS -- Modbus carries
no IP configuration -- so its address is held only by the DHCP lease.

The gateway's DNS name for the lease looked like it survived adoption
(2026-09-26), but it did not: the SmartConnect port sends **no hostname** in
its DHCP requests (the lease line on the console shows `*` for the name), so
the name was the deleted client record's, left in dnsmasq's lease file until
the gateway next rebooted and rebuilt the lease without it. That reboot came
a week later and the bridge failed every collect for two days
(`lookup ...: no such host`) before anyone noticed (2026-10-05). The gateway
names only devices that send a hostname themselves, and nothing can set one
on the SmartConnect port. So give the unit a **static DNS record** in the
controller (Settings → Routing → DNS, or `v2/api/site/<site>/static-dns`) at
its leased address and point `url:` at that name. The Modbus client dials the
name on every reconnect, the collector re-resolves it each cycle and reports
the resolved address (logging a move), and the bridge's `ip` defaults from
it. The record is as static as the lease: if the lease ever moves, the record
is edited by hand (a bridge-written record is queued in the feature map).
The loop withholds informs after five failed collects, so the controller
shows the device offline rather than stale, which is how this was found.

The controller itself offers **no** way to learn an adopted device's real
address afterwards: an adopted MAC appears in neither `stat/sta` nor the v2
active-clients list, and there is no lease endpoint. It only knows the
address the device reports.

## 8. Verified live (Network 10.6.106, 2026-09-26)

- Live register read against the real unit: identity, rating, load (~80 % of
  1350 W), voltages, battery state and both outlet groups decode to the
  values NUT's `apc_modbus` reports for the same unit. That capture is the
  fixture.
- **Adopted**, one click in the device list; handshake in ~10 s (`authkey
  adopted` -> `CONNECTED`), both `system_cfg` pushes accepted without
  applying (read-only), device renamed by provisioning, inform interval set
  by the controller (86 s). No unhandled commands.
- **The controller kept `vbms_table` and parsed `battpool` field for field**
  -- read back from its own `stat/device` record: `batteryLevel`,
  `timeToRemain`, `ischarging`, `is_battery_mode`, `device_total_power_output`
  / `_budget`, output V/A, input V, power factor, `bms_run_anomaly`. The
  device page renders a real UPS: "Power Utilization 1075.73/1350 W 80 %",
  "Battery Ready 100 %", "Operating Mode Line", output voltage, power
  factor, power, current, live per cycle. The emitter was spec-derived
  (no real UniFi UPS inform exists on site); the controller's behaviour is
  now the verification.
- `smart_power_caps` 0 and `hw_caps` 0 stored as sent; `total_max_power`
  1350; satisfaction 100; `uplink` composed by the controller from the
  `"eth0"` string, with the operator-supplied netmask carried through.
- **Topology parent: first none, then placed.** Adopted first under a
  synthetic MAC (to keep the real port's client record and reservation): no
  parent after many cycles, every reachability field verified correct in the
  controller's record. Re-adopted the same day under the real MAC: placed on
  `access` port 24 within 20 s of CONNECTED. The controller places by
  finding the device's MAC on a switch port; `docs/topology-placement.md`.
  The trade: adoption under the real MAC deleted the unit's client record,
  its fixed-IP reservation and its client DNS name (accepted).
- **"Update Available"**: the controller offers the UPS 2U firmware
  (`upgradable: true`) because the honest version "15.5" is older than the
  model's release. The rule (as for the ECS Core) is to **accept it**: the
  emulated upgrade persists the requested version and reports it from then
  on (`firmware: 1.6.1.413`, with `firmware_base: 15.5` kept in the state
  file), and never touches the unit. Verified 2026-09-26: `upgrade to
  "1.6.1.413" requested (emulated reboot)`.
- **Safe Shutdown Pairing** lists the gateway as "Not Compatible", tooltip
  "UPS 2U does not support <gateway>. UPS 2U Pro is recommended instead."
  Pairing is the controller shutting a paired UniFi OS console down cleanly
  when the UPS reports battery mode with `timeToRemain` under a threshold;
  the UPS side is those two fields, already sent, and nothing is pushed to
  the UPS. The 2U pairs with UNVR/UNAS-class consoles; the 2U Pro adds the
  UDM class. Claiming `USPDA2B` would offer it, at a cost: it is `type: usp`
  (two gates reject that today, `internal/device/descriptor.go` and
  `main.go`, and no bridged device has informed as `usp`), all eight of its
  outlets are metered (`outlet_caps 65539`; the map has whole-load only),
  firmware 7.3.109, and a re-adoption. Only worth it if the console is
  actually on this UPS. Open.
- **NUT Server** (Settings → UPS Settings): "Shares UPS status with other
  devices. Use the ID / Hostname and port when configuring third-party
  devices for safe shutdown." On a real UniFi UPS it starts a NUT `upsd` on
  the UPS; gated on `smart_power_caps` bit 1, which was claimed 0 on that
  day and is claimed by every UPS since 2026-09-27 (§12). (A NUT server *in the bridge* would be a real
  feature: it holds every NUT variable, and the upsd protocol is plain text.)
- **No outlet editor for a UPS 2U** in this version (§6b): Overview,
  Insights, Settings only. Outlet control reaches the bridge via the API.

## 9. Things that will bite

- A burst of short-lived connections made the unit refuse connections for a
  while; the client keeps one session open and reads the four blocks.
- The two-register status word is big-endian by register (register 0 is the
  high word). Get it backwards and every status bit is silently wrong.
- There is no per-outlet or per-group metering in the map: output power is
  the whole load. "Which outlet is unused" cannot be read; it has to be known.
- The map has no charging bit; charging is "on mains below 100 %".
- **The unit cannot send syslog.** The SmartConnect port is not a
  management card: it talks to APC's cloud and, once enabled, Modbus, and
  has no syslog client, event log or web page. The controller's remote
  logging host (`syslog.remote.*`) has nowhere to go. The unit's events (on battery,
  transfer cause, self-test) are in its registers, so the bridge writes the
  log lines itself: one `power-event` line per transition (§13).

## 10. Deploying

(2026-09-27: the UPS lives in the one shared container again -- the separate
stack below was worth it while the driver was new and rebuilt hourly, and
nothing more. The shared container sits on the `lan` macvlan, so the NUT
server answers at the container's own LAN name.) The original advice, kept
for a driver's first days:

Give the UPS its own stack -- compose file, image tag, state volume, env --
rather than adding it to a stack that holds other adopted keys: a rebuild of
this driver then never recreates the switch or PDU bridge. Its env needs
only the controller API variables; the port has no credentials. The state
volume layout is `state/<name>/device.json` (mode 600, the image's uid
65532), the same as every other device. Move an adoption by stopping the old
instance first, then copying that file, then starting the new one -- one
bridge holds a key at a time.

## 11. Outlet control -- built, unit-tested, not exercised on the unit

Clint's call (2026-09-26): the code is in place and covered by synthetic
tests; no command has been sent to the unit, which carries a whole rack at
~80 % load. **Enabled the same evening** (`control: {outlets: "2"}` in the
deployed config, stack rebuilt from `8630fe0`): the container came up with
`control: switching and naming outlets 2`, the startup reconcile applied
`0 of 0 outlets changed` (the hold cleared trivially -- the controller had
no stored outlet state to disagree with), and the controller then built its
overrides from the reported rows. The first real command is still Clint's
to send.

What it does when on:

- The controller's outlet editor (Active / Disabled on row 2) arrives as
  `outlet.2.relay_state`; **Power Cycle** arrives as `relayctl`. Both go to
  the outlet command word at register 1538 (function 16, two registers,
  high word first): command bit | target-group bit -- `0x0204` off,
  `0x0202` on, `0x0210` reboot for Group 1 -- exactly NUT's `apc_modbus`
  encoding for `load.off` / `load.on` / `load.cycle`. The tests hold the
  frame byte for byte.
- **Strict diff.** A push that matches the device writes nothing; the loop
  re-applies every cycle and a group relay is real load.
- **The Main group is never commanded.** Its target bit exists in the
  register; the driver never sets it, refuses a push or a cycle for row 1
  with one log line, and reports the row without a relay bit so the editor
  is not offered in the first place.
- **The first outlet push of a run is held if it would switch anything.**
  Per process, not from state: a bridge that ran read-only has an applied
  cfgversion, yet the controller's stored outlet state and the device may
  disagree the moment control is enabled, or after any restart (someone
  toggled at the LCD; a slot edited while nothing listened). The loop logs
  `HOLDING the first outlet push of this run` and applies nothing until the
  UI is set to match the device -- a push that changes nothing goes through
  and ends the hold. `control.allow_initial_changes: true` overrides.
  An outlet command that could not be confirmed (a time-out after it was
  sent) is not sent again by itself: the unit may have done it. While the
  unit runs on battery the bridge switches no group on: the group may have
  been shed, and switching it on would spend the battery that keeps the rest
  up. The controller's "on" is applied once mains is back.
- Sockets are not individually switchable on this hardware: Group 1's relay
  switches its whole bank. Which sockets that is, is printed on the rear
  panel; nothing in the map says. On the SMTL1500RM3UC the rear panel has
  two rows of three NEMA 5-15R: the **upper row is labelled "GROUP 1"**
  (the switched group, row 2 in the bridge) and the **lower row is the
  unswitched Main group** (row 1); both rows sit under one
  "Battery/Surge Protected Outlets" label -- every socket is battery-backed
  (APC's rear-panel diagram, 2026-09-27).
- **Load shedding is the unit's own feature for "the half I can lose".**
  Each group has a `LoadShedConfigSetting_BF` (1054 Main, 1056 Group 1) and
  thresholds: shed after N seconds on battery (1068) or when runtime
  remaining falls to X seconds (1064), optionally through the group's off
  delay and with a manual restart. The driver reads them (config block
  widened to 1073) and logs each group's policy at start. **On this unit
  nothing sheds** -- both groups run until the battery is exhausted --
  which is what makes "two PDUs on the UPS, one expendable" a policy the
  UPS is not yet enforcing. **`options.shed_on_battery_after: 30s`** makes
  the bridge hold every switched group to that policy: at start it reads
  the group's `LoadShedConfigSetting_BF`, and only if the policy differs
  writes the threshold (`LoadShedTimeOnBatterySetting`, one register) and
  then the config word with the TimeOnBattery bit set and UseOffDelay /
  ManualRestart cleared (immediate shed, automatic return; the other
  condition bits are left alone), reads the block back and logs what the
  unit holds. A refused write is a logged warning, not a failed start. The
  Main group is never written. Absent, the unit's policy is left as it is
  -- the bridge never clears a policy. Chosen 2026-09-27: the expendable
  PDU (~130 W of ~1080 W) is on Group 1, so
  shedding it 30 s into an outage leaves the important PDU the battery.
  **`shed_on_battery_after: never`** is the way back: every switched
  group's TimeOnBattery bit is cleared and its threshold set to the unit's
  "never" (32767), the group's other conditions and the Main group left
  alone, then read back and logged the same way. Added 2026-11-28, when
  Group 1 stopped being expendable: since a re-rack its PDU feeds the
  network core, so a 30 s shed would take the network down while the
  servers ran on.
  **Applied live 2026-09-27 15:31 UTC**: the SmartConnect port accepted
  both function-16 writes (the first writes the bridge has ever made to
  the unit -- so the outlet command path's transport is proven too), the
  read-back decoded `load shed: after 30s on battery` for Group 1 with the
  Main group unchanged, and a restart wrote nothing (idempotent). What
  remains unexercised is the shed itself: the unit acting on the policy in
  a real outage (or a self-test long enough to trip it, which a 30 s
  threshold makes unlikely -- and is not something to arrange without
  Clint).

Enabling it: `control: {outlets: "2"}` in the deployed config (not "all" --
row 1 is refused anyway, but say what you mean), rebuild and recreate the
stack, then check the log for the hold. The first real test is Clint's to
run, on a bank known to carry nothing.

## 12. NUT server -- the controller's "NUT Server" switch, made real

A real UniFi UPS runs a NUT `upsd` on itself when the switch under Settings →
UPS Settings is on; third-party hosts point `upsmon` at it. The bridge can
be that server: every UPS claims `smart_power_caps` bit 1 (since 2026-09-27
unconditionally -- the controller's UI bundles a `nut_server` block into
every save of a UPS's settings and rejects the save for a device without
the claim, so even a rename failed on the Back-UPS until it claimed it;
`control.nut` is accepted but no longer needed), which is what makes the
controller offer the switch's form (ID / Hostname, Port, optional Login
Credential) and push its settings; `internal/nutd` serves the session's
latest snapshot in NUT's own vocabulary, and starts only when the switch
is on.

**The wire (captured 2026-09-27, `system_cfg-ups-nutserver.txt`).** The
switch stores `nut_server {enabled, id, port, credential_required,
username, password}` on the device record and pushes

```
nutserver.status=enabled
nutserver.id=ups
nutserver.port=3493
nutserver.credential=disabled
nutserver.username=
nutserver.password=
```

in `system_cfg`; the controller also plants `nut_client_ips: []` on the
record once the capability is claimed. The bridge parses the block
(`unificfg.NUTServer`), hands it to the server on every applied and
reconciled push (`informloop.Config.NUT`), and reports the addresses of
logged-in clients as `nut_client_ips` (no real UPS inform carrying that key
has been captured; the shape mirrors the controller's own). Switching the
UI off pushes a config without the block, which stops the listener.

**"ID / Hostname" is the NUT name, nothing more.** The form's one field
becomes `nutserver.id` and no hostname leaves the controller; the label
reflects NUT's `<name>@<host>` habit of naming a UPS after its host. Keep it
`ups`: a client is configured as `ups@<address>`, and Synology's NUT client
hard-codes the name `ups` (with `monuser`/`secret`, which this server
accepts while "Login Credential" is off). The `<host>` half is wherever the
bridge answers -- for a real UniFi UPS the device's own address, for this
bridge the container's (Deployment, below) -- which the UI cannot know.

**What it serves.** `LIST UPS` / `LIST VAR` / `GET VAR` as `upsc` and
`upsmon` use them; `USERNAME` / `PASSWORD` / `LOGIN` (the pushed
credential when "Login Credential" is on, any when it is off), `PRIMARY`
granted to a logged-in client so an upsmon primary does not log errors,
`LIST CLIENT`, `GET NUMLOGINS`; `STARTTLS` refused as unsupported; `FSD`,
`SET`, `INSTCMD` refused -- the server is read-only, the controller owns
control. Variables: `ups.status` (`OL`/`OB` + `LB CHRG BYPASS OFF OVER
TRIM BOOST CAL TEST ALARM`), `battery.charge/runtime/voltage[/temperature]`,
`ups.load/realpower[.nominal]/power[.nominal]`, `input.voltage` and
`output.*` only when measured, the transfer thresholds, identity, and
`outlet.group.N.*` for the two groups. A host that only ever got charge and
runtime over USB (this generation's HID carries no load or voltage) gets
the full set from here.

**Deployment.** The bridge binds all interfaces on the pushed port. With
the container on a macvlan network it has its own LAN address and DNS name
(the gateway names the lease from the container's hostname), and that is
the NUT address; on a bridge network the port has to be published
(`3493:3493`) and the host's address used instead. Clients address it as
`<id>@<that name>`: `upsc ups@<host>` lists every variable; `upsmon` `MONITOR ups@<host> 1 <user> <pass> secondary` (any
user/password when the credential switch is off). Nothing here shuts the
UPS down: a NUT client that reaches `LB` shuts *itself* down, which is the
point.

## 13. Power events -- the log line the unit cannot send (2026-10-30)

The SmartConnect port has no syslog client (§9), so an outage on this UPS
left no line in any log: the APC cards next to it syslog their own events,
this unit had only the bridge's poll. The driver now asks the loop for
power-event lines (`devicemodel.PowerEventSource`), and `internal/powerevent`
turns the polls into **one line per transition**, written by the bridge's
own logger, so it lands wherever the container's output goes:

```
[ups] 2026/10/30 12:01:10.000000 power-event level=error device=ups name=example-ups model=SMTL1500RM3UC event=on_battery power=battery output=on charge=100 runtime_s=376 load_w=1067 load_pct=79 input_v=0 cause=...
```

| Field | From |
|---|---|
| `level` | `error` for the alarms, `info` for the recoveries, `warning` for an abnormal initial state and a refused/aborted self-test. First on the line, so a shipper that reads `level=X` near the start of a line stores it |
| `device` | the config entry's `name:` |
| `name` | the controller's name for the device, `resolv.host.1.name` from the last applied push (the UniFi name with spaces removed; persisted, so known on the first cycle after a restart; omitted before the first push). It need not match the unit's DHCP/DNS name |
| `model` | the unit's SKU (register 548), else its model string |
| `power` `output` `charge` `runtime_s` `load_w` `load_pct` `input_v` | the reading that showed the change; `input_v=0` = no input reading (on battery the unit reports the input as not applicable) |
| `cause` | `UPSStatusChangeCause` (register 2) on `initial_state`, `on_battery`, `ac_restored` |

| Event | Level | When |
|---|---|---|
| `initial_state` | info, warning if any alarm is already active | the first reading after a start: the baseline, never logged as transitions; `active=` names what is on (`none`, or e.g. `on_battery,overload`), `test=` the last self-test outcome when the unit holds one |
| `on_battery` / `ac_restored` | error / info | status bit 2; `ac_restored` carries `on_battery_s` |
| `low_battery` / `battery_ok` | error / info | shutdown-imminent (register 18), the unit's own low-runtime warning (the Main group's `OutletStatus_BF` bit 14, against the threshold set at its display), or runtime below `low_runtime` (default 2 min); `reason=` says which. Clears at 20 % above the threshold; `low_s` |
| `overload` / `overload_cleared` | error / info | status bit 21 (at once, `reason=ups_overload`), or output at or above `load_alarm_w` (default: the 1350 W rating) held for `load_alarm_after` (default 0: the first poll; `held_s=` says how long it held); clears below `load_clear_w` (default 5 % under the alarm level) held for `load_clear_after` (default 0: two polls); `overload_s` from the first poll over to the first under. The controller's overload alarm follows the same state (§15) |
| `output_off` / `output_on` | error / info | status bit 4; `off_s` |
| `self_test` | info passed, error failed, warning refused/aborted | `ReplaceBatteryTestStatus_BF` (register 23) changing to a final outcome; `result=` |
| `comm_lost` / `comm_restored` | error / info | 3 failed polls in a row (`failures`, `since_s`, `error="..."`, the last good readings) / the first success after (`failures`, `lost_s`); a change that happened in the gap is logged right after |

**Debounce.** An alarm is logged on the first poll that shows it; its
recovery only after two polls in a row agree, so an input that flaps between
two polls is one outage with its whole length. Durations run from the first
poll that showed the alarm to the first of the two that showed it gone.

**What the poll cannot see.** The loop polls once per inform interval (65-80
s here): an outage shorter than that can fall between two polls and leave no
line, and an `on_battery` line can be up to one interval late. The unit
holds only its last self-test outcome, so a test that ends the way the
previous one did, between two polls, is not seen. None of this was
exercised against a real outage: the transitions are unit-tested against
the captured registers with the status bits changed (`powerevent_test.go`),
and the live check was the `initial_state` line.

The two APC cards (`apc-pdu`, `apc-backups`) do not ask for these lines:
they syslog their own events (`docs/drivers/apc-pdu.md`, `apc-backups.md`), and the
bridge would only duplicate them.


## 14. Netmask, gateway and gateway MAC -- from the site, not the config (2026-11-15)

Modbus carries no IP configuration, so the unit's `netmask` and
`gateway_mac` were config options from the first day. The fleet audit of
2026-10-31 ("UniFi is in control") left them as the last hand-typed
placement fields. They now come from what the controller and the network
already know. The options stay as overrides. The code is shared with
`apc-backups` (`internal/drivers/reach`, `devicemodel.SiteNetworkUser`).

| Field | From | Override |
|---|---|---|
| prefix (`netmask` in the inform) | the controller's `rest/networkconf`: the enabled corporate or guest network whose `ip_subnet` holds the unit's address (longest prefix wins) | `options.netmask` |
| gateway (`System.Gateway`) | the same network's `ip_subnet`, which is the gateway's own address with the prefix (`198.18.0.1/16` in the capture) | `options.gateway` |
| `gateway_mac` | the bridge's own neighbour table (`/proc/net/arp`, complete entries) for that gateway, read only when the bridge has an address on the unit's subnet | `options.gateway_mac` |

- **The bridge reads the controller with its API key** (`DUI_UNIFI_API_KEY`,
  the same one naming uses), and caches each answer for five minutes. A
  failed read keeps the last good answer. Without a key, or with no network
  holding the address, only the options say anything, and the start-up log
  says so.
- **VLAN-only networks are left out.** One in the capture carries an
  `ip_subnet`, but nothing has shown that its gateway is the address
  written there (a VLAN-only network is one UniFi's gateway does not serve).
  A unit on such a network needs the options.
- **The gateway MAC needs the bridge on the unit's segment.** The deployed
  container has a leg on the LAN (its macvlan, CLAUDE.md §4), so its kernel
  resolves the gateway exactly as the unit's segment does. A bridge whose
  addresses are all on other subnets knows only its own gateway, which is
  not the unit's. There it reports **no** gateway MAC unless
  `options.gateway_mac` is set, and logs that once. Placement does not wait
  on it: the parent comes from the switch port that sees the unit's MAC
  (`docs/topology-placement.md`). Both UPSes were placed throughout the
  weeks their `gateway_mac` was wrong (below).
- **A missing entry is resolved, not guessed.** When the table has no
  entry for the gateway, the bridge sends one UDP datagram to the gateway's
  discard port (9), at most once a minute. The kernel resolves the address
  first, and the next collect reads the entry. An entry that ages out keeps
  the last one seen.
- **Each disagreement is logged once.** When an option overrides a
  different derived value, the log says both, for example
  `options.gateway_mac … overrides …, the gateway … as the bridge's
  neighbour table has it`. Removing the option is the operator's call.
- **Why it mattered.** The site's gateway was replaced after the options
  were written. The UPSes went on reporting the old gateway's MAC while
  every bridge that reads its own table (the PDU, the Arista, the Podman
  host) reported the new one. The old gateway answered ARP one MAC above
  the one the controller lists for it; the new one answers with exactly the
  listed MAC. A rule taken from one gateway does not carry over to the next.

Tests: `internal/unifiapi/subnet_test.go` over the controller's network
list (`docs/fixtures/controller-11.0.99/rest-networkconf-subnets.json`,
captured 2026-11-15, reduced to the fields read, scrubbed with each real
subnet mapped into 198.18.0.0/15) and `internal/drivers/reach/reach_test.go`
over the bridge container's own network namespace, read with `nsenter`
on the host (`docs/fixtures/bridge-linux-6.12/`, scrubbed by
`sanitize-controller.py --text` with the same subnet mappings, so the
gateway is the same address in both).

Live (2026-11-16): deployed with both UPSes' `netmask`, `gateway_mac` and
`gateway` options removed. Both report the site network's /16 and gateway,
and the gateway MAC every other bridge in the container reports. Both kept
their topology parents. Before the options were removed, the log named the
stale MAC each one overrode. The nudge for a missing neighbour entry has not
run live: the container always holds the gateway's entry.

## 15. The controller's overload alarm -- held, and named for what it says (2026-11-29)

**What the controller does with each `bms_run_anomaly` bit** (Network
11.0.99, live: the bridged Smart-UPS's own record and alerts, and a stub
UPS 2U Pro adopted for the test, [`stub.md`](stub.md)). Every alert is in
the controller's system log (`/proxy/network/v2/api/site/<site>/system-log/all`,
the same POST body as `device-alert`, which does not list them) under
category `POWER`; the labels are the ones Settings -> Notifications offers
(`system-log/setting`).

| Signal | Alert key, severity | Label / text |
|---|---|---|
| `is_battery_mode` true | `DEVICE_UPS_BATTERY_POWER`, MEDIUM | "UPS Battery Power In Use": "<device> has lost AC power and has 100.0% of battery power remaining." |
| `is_battery_mode` back to false | `DEVICE_UPS_POWER_RESTORED`, LOW | "UPS AC Power Restored" |
| bit 1024 | `DEVICE_UPS_OFFLINE_TIME`, HIGH, type `UPS_OVERLOADED` | "UPS Overload Shutting Down": "<device> is overloaded and will shut down within the next five minutes." |
| bit 64 | `DEVICE_UPS_OFFLINE`, HIGH, type `UPS_OVERLOADED` | "UPS Overload Shutdown": "<device> has shut down due to overload." |
| bit 4096 (battery low), bit 16384 | none (each set for two informs on the stub, on mains at 100 % charge) | -- |

Bit 64 with `is_battery_mode` raised both alerts in the same second.
A bit set raises its alert once; clearing it raises nothing (no
"overload cleared" alert exists), and setting it again raises it again.
There is no milder overload alert: the controller's vocabulary for a UPS
is these four.

**What went wrong before.** Until this day the payload set 1024 from one
reading at or above 100 % (or the unit's flag) and 64 above 120 %, with no
hold and no clear band. The rack's load sits around its rating, so every
crossing of 100 % was a new HIGH "will shut down within the next five
minutes": 55 on 2026-11-28, while the bridge's own `overload` line, which
already cleared only at 95 %, fired 11 times. The unit's own overload flag
(status bit 21) never set and it never shut down. `load_alarm_w` moved only
the log line.

**Now.** The power-event tracker (§13) decides the overload once, and both
the `overload`/`overload_cleared` lines and the payload follow it
(`Battery.OverloadAlarm`, set by the tracker after each collect):

- The unit's own overload flag raises it at once (`OverloadDevice`).
- A measured load at or above `load_alarm_w` (default: the rating) raises
  it once it has held for `load_alarm_after` (default 0: the first poll);
  a reading under the level restarts the wait.
- It clears once the load has held under `load_clear_w` (default 95 % of
  `load_alarm_w`) for `load_clear_after` (default 0) and two polls in a
  row, and the unit's flag is off. A reading between the two levels keeps
  it.
- `overload_alarm: unit` keeps the load's overload in the log only: the
  controller is told of the unit's own flag alone.
- While it is held, the payload sends 1024; 64 only if the unit's output is
  off while it is held. A load over 120 % with the output on is 1024: the
  controller would otherwise announce a shutdown that has not happened.

Deployed 2026-11-29 at the site's chosen level and hold; the record's
`bms_run_anomaly` went from 1024 to 0 on the first inform. An alert raised
by a held overload of the real unit has not been seen yet (the load has not
held the level that long since).

Every device with a battery gets the same tracked alarm: the loop runs a
tracker for each device, writing lines only for one that asks for them
(`PowerEventSource`), so `apc-backups` (whose card logs its own events)
now reports a held overload too, with the defaults.

Tests: `internal/drivers/apc-ups/powerevent_test.go` (hold, a dip restarting
it, the band, the clear hold, the unit's flag immediate and severe, a start
already over, `overload_alarm: unit`, the options) and
`internal/device/ups_test.go` (which bit for which state).
