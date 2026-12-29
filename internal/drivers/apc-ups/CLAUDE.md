# apc-ups — facts that cost time

Read `internal/drivers/CLAUDE.md` first. Full write-up: `docs/drivers/apc-ups.md`.

- **The SmartConnect port serves Modbus TCP (502).** Schneider's FAQs say the
  green port has no local interface; that is true of management, not of
  Modbus. APC's own *SMTL Series Firmware Release Notes* (UPS 01.3, ID 1026,
  SKUs incl. SMTL1500RM3UC): "Added support for Modbus over TCP on
  SmartConnect port." It ships **disabled**: LCD → Configuration → Menu Type
  → Advanced, then Configuration → Modbus. Until then 502 is *refused* (the
  stack answers with RST), not filtered — refusal proves the host is up.
- **Read in the four blocks NUT's `apc_modbus` uses** — (0,27), (128,44),
  (516,120), (1026,48; NUT reads 22) — on one persistent connection. The map is sparse: a
  read across an undefined address gets exception 0x02, and a burst of
  short-lived connections made the real unit refuse connections for a while
  (2026-09-26). Never probe it with a socket-per-register scanner.
- **Two-register values are big-endian by register**: register 0 is the
  high word of `UPSStatus_BF`. A live 0x2002/0x0000 decodes to online + ECO
  exactly as NUT reports; swapping the words silently loses every status
  bit. The outlet-group on-bit is in the *low* word of its field.
- Fixed-point scales (fractional bits) from `apc_modbus.c`, checked live:
  load 8, apparent 8, charge 9, battery V 5 (signed), battery °C 7 (signed),
  output V 6, output A 5, output Hz 7, input V 6, efficiency 7 (signed).
  Real W = load% × register 589 (real-power rating); VA likewise with 588.
- Sentinels: input voltage `0xffff` = not applicable; efficiency negative =
  a reason code, not a value. Leave `HasInput`/`HasEfficiency` false.
- There is **no charging bit** in the map; charging is derived as "on mains
  below 100 %", which is what the USB HID feed reported as `CHRG` for the
  same unit. There is **no per-outlet or per-group metering** — output
  current/W/VA are aggregate.
- NUT's own status code reads `regbuf[18]` for both shutdown-imminent (LB)
  and needs-replacement (RB); the second looks like a bug, so no
  replace-battery flag is derived from it here.
- Modbus does not expose the port's MAC, netmask or gateway. `options.mac`
  supplies the MAC. Since 2026-11-15 the netmask and gateway come from the
  controller's `rest/networkconf` and the gateway MAC from the bridge's own
  neighbour table (`reach`, `docs/drivers/apc-ups.md` §14); `netmask`,
  `gateway` and `gateway_mac` override them. The controller already lists the port as a client under that MAC, and
  **adopting a device deletes its client record and any fixed-IP
  reservation** (the PDU lost its address this way) — give the unit a manual
  address, or accept that, before adopting.
- **Outlet control is built and never exercised on the unit** (Clint's
  call). Command word at 1538: `cmd | (1 << (8+group))`, high word first,
  function 16 -- `0x0204`/`0x0202`/`0x0210` = Group 1 off/on/reboot. Tests
  hold it byte-exact to NUT's `apc_modbus`. Groups only (one relay per
  switched group); the Main group (row 1) is reported without a relay and
  refused if pushed. Outlet control has been on since 2026-09-26 evening (rebuilt from 8630fe0);
  no command has been sent yet. Since 2026-10-31 `control.outlets` is unset in the deployed
  config, which means all outlets: Group 1 is still the only one that can switch, since the Main
  group is refused and the placeholder rows 3-8 are ignored ("the unit has 2 outlet groups").
- **The loop holds the first outlet push of a run** that would switch
  anything (`OutletPlanner`), per process -- a read-only bridge has an
  applied cfgversion, so the ports' from-state hold would not fire when
  control is first enabled. A push that changes nothing ends the hold.
- Fixture `docs/fixtures/apc-smtl-15.5/registers.txt` is the live capture,
  scrubbed by `scripts/sanitize-apc-ups.py` (serial and UPS-name words).
  No real UniFi UPS inform exists on site, so the `vbms_table` emitter is
  spec-derived from unifi-emu's PROTOCOL.md rather than capture-verified.
- **Model choice facts (2026-09-26).** UniFi's whole UPS lineup, per its
  fingerprint DB, is UPS Tower (`USWDA23/24`, 5+5 outlets), UPS 2U
  (`USWDA25/26`, 4+4) and UPS 2U Pro (`USPDA2B/2C`, 8/9 metered). The
  `USPDA29`/`USPDA31` codes in unifi-emu's protocol notes are **not in the
  fingerprint** -- the controller would not know them. The pinned emu
  **v0.5.5 mislabels the 2U Pro as `type usw`**; the newer catalogue and the
  fingerprint say `usp`, so `descriptor.go` corrects the wire type
  (`wireType`). **Claimed as the 2U Pro since 2026-09-26 evening**: it is
  the only UPS model that offers Safe Shutdown Pairing for a UDM-class
  console, and the gateway is on this unit. The `usp` path took the inform,
  placed the device and stored the power tables; it rejects `port_overrides`
  (provision names only, `Client.PowerPath`) and does not store
  `total_max_power`/`power_source`. Its picture is eight single cells, one
  per row. The Pro's per-outlet metering is simply not claimed on the rows.
- The config validator rejects a `url` without username/password (the guard
  for API endpoints). Modbus has none: the device entry needs **`auth: none`**
  or the bridge exits at startup before informing anything.
- **Adopted 2026-09-26; the controller keeps `vbms_table`.** Read back from
  `stat/device`: every `battpool` key stored with the value sent, the UI's
  load ring and battery card live. Verified, not just spec-derived.
- **A synthetic MAC costs the topology parent.** The controller places a
  device by where its MAC appears on a switch port; a locally-administered
  address is seen nowhere, so `uplink_mac` never fills and the page says
  "Connected To -". Real-MAC devices (the PDU) are placed. The trade is the
  reservation on the real client record, which adoption under the real MAC
  deletes.
- The eight profile outlet slots are drawn with no rows sent, all green; the
  controller plants an empty `outlet_table` itself.
- "Update Available" is the honest version "15.5" losing to the UPS 2U's
  release number. The rule is to accept it (ECS Core precedent): the
  emulated upgrade persists and reports the controller's version, base kept.
- **`gateway_mac` is the gateway's L2 address on the segment**, from a
  neighbour table there, never from the controller's listed MAC for the
  gateway device: the first gateway answered ARP one MAC above the listed
  one, its replacement with the listed one itself. The hand-typed option
  kept the first gateway's MAC for weeks after the swap, while the PDU, the
  Arista and the Podman host followed it on their own. The bridge's own
  table is now the source, read only when the bridge has an address on the
  unit's subnet (§14).
- **The port refuses a new connection for a moment after a session closes.**
  Restarting the bridge (SIGINT, reconnect ~0.3 s later) got `connect:
  connection refused` on the first attempt; `main.go`'s start retry
  succeeded 15 s later. Expected, not a fault -- one Modbus session at a
  time, and the stack takes a beat to free it. Don't tighten the retry.
- **Dial the lease's DNS name.** The gateway keeps a DNS name for the DHCP
  lease itself (the unit's DHCP hostname), and it survived adoption deleting
  the client record -- verified. `url:` = that name; the collector
  re-resolves every cycle and reports the address, `main.go` defaults `ip`
  from it. The controller exposes no address for an adopted real MAC, so
  this and the host's neighbour table are the only discovery paths.
- **Forget = `cmd/sitemgr delete-device`.** `cmd/devmgr delete-device` returns
  `rc: ok` and leaves the record (seen twice, 2026-09-26); `sitemgr` removed
  it in seconds. `cmd/devmgr adopt` and `cmd/devmgr upgrade` do work.
- **The UPS 2U picture is two multi-cells, coloured by outlets 1 and 5 only**
  (the adopted unit's panel, 2026-09-26: seeding outlets 3-8 off turned the
  bottom row grey; `docs/drivers/apc-ups.md` §6b): rows 2-4 and 6-8 never colour
  anything, the row data is table merged with override (override on top,
  and the stored table already carries the override's relay_state), and
  there is **no outlet editor for a UPS 2U** in Network 10.6.106 -- the
  API (`PUT rest/device` `outlet_overrides`) is the only way a relay push
  reaches the bridge. The provisioner seeds the placeholder overrides off
  so the surge row draws "Not Powered". `docs/drivers/apc-ups.md` §6b.
- **Safe Shutdown Pairing needs the 2U Pro (`USPDA2B`, `type usp`) to
  offer a UDM**; NUT Server is gated on `smart_power_caps` bit 1, which
  every UPS claims since 2026-09-27. Both in `docs/drivers/apc-ups.md` §8.
- **The config block is read 1026..1073 (48 registers), past NUT's 22**, to
  reach the outlet groups' load-shed settings. Names from APC's *Modbus
  Register Map - Smart-UPS* (990-9840A, the SMT/SMX/SRT map): 1029 is
  `MOG.TurnOffCountdownSetting` (NUT's "shutdown delay"), 1034 `SOG0`'s
  (90 s on this unit), 1054/1056 `MOG`/`SOG0.LoadShedConfigSetting_BF`
  (bits 0 UseOffDelay, 1 ManualRestart, 3 TimeOnBattery, 4 RunTimeRemaining,
  5 UPSOverload), 1064/1068 SOG0's runtime / time-on-battery thresholds,
  1072/1073 the MOG's; 1048-1053 are undefined and read 0xffff inside the
  block. `OutletStatus_BF` bit 7 = PendingLoadShed, 14 = LowRuntime.
  **On the unit neither group sheds** (config 0, time-on-battery 32767 =
  never), so both PDUs stay on until the battery is exhausted; the start-up
  log now prints each group's policy (`LoadShed`). The registers are
  ReadWrite -- `shed_on_battery_after` sets a shed policy (next item);
  without it the bridge only reads them.
- **`shed_on_battery_after` writes the unit's load-shed policy** (the
  driver's second and only other write path besides the command word):
  `1068+g` = seconds, then `1056+2g` low word = existing bits with
  TimeOnBattery set and UseOffDelay/ManualRestart cleared; read back and
  logged. Idempotent -- a unit already holding the policy gets no write.
  The Main group is never written and an absent option never clears
  anything. Live result recorded in `docs/drivers/apc-ups.md` §11.
- **NUT server (2026-09-27).** Every UPS claims `smart_power_caps` bit 1
  (`control.nut` is accepted and no longer needed: without the claim the UI
  cannot save the device's settings); the controller then offers the NUT Server form and pushes
  `nutserver.status/id/port/credential/username/password` (captured:
  `system_cfg-ups-nutserver.txt`) and plants `nut_client_ips: []`.
  `internal/nutd` runs upsd's protocol over the session snapshot; the loop
  hands every push's block to it. Publish 3493 on the container. The claim
  is a session setting, not a driver capability -- the server is the
  bridge's.
- **Power-event lines (2026-10-30).** The unit cannot syslog, so the
  collector implements `devicemodel.PowerEventSource` and the loop logs one
  `power-event level=… event=…` line per transition (`internal/powerevent`,
  `docs/drivers/apc-ups.md` §13). Register 23 is
  `ReplaceBatteryTestStatus_BF` (self-test outcome, 0 on the captured unit),
  the Main group's `OutletStatus_BF` bit 14 the unit's own low-runtime
  warning, register 548 the SKU (`System.SKU`). Never test it by pulling
  mains, running a self-test or switching a group.
