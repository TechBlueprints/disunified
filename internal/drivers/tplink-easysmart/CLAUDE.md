# tplink-easysmart — facts that cost time

Read `internal/drivers/CLAUDE.md` first. Full write-up: `docs/drivers/tplink-easysmart.md`.

- **The web UI is dead on this firmware.** Every GET (`/`, `/login.html`, …)
  answers `501 Not implemented`: port 80 is open and serves nothing. Do not
  build a path on HTTP scraping; the native UDP protocol is the only way in.
  A later firmware may differ — probe before assuming either way.
- **UDP switch 29808, host 29809 — two sockets, not one.** The driver binds
  `:29809` to receive and `:29808` to send (`NewUDPTransport`). A single
  ephemeral send socket still receives nothing, because the switch replies to
  the *datagram's* host address on 29809 rather than to the source port, so a
  one-socket version looks exactly like an unreachable switch.
- **The whole datagram is RC4'd with a fixed public key**, header included.
  Obfuscation, not authentication. smrt's `decode()` mutates the key in
  place: copy it per call or the second request decrypts to garbage.
- **Errors arrive as reply headers, not as garbage.** `error_code` 7 is
  wrong credentials and 8 is access denied; both are *replies*, so a driver
  that only validates the payload decodes a truncated identity block and
  reports an empty device. `get()` checks the header first — keep it that way.
- **The identity get (TLV 2) is all-or-nothing.** It returns TLVs 1–9
  together. Getting TLV 1 or 3–8 *alone* returns no reply at all, so a read
  loop that asks field by field just times out.
- **There is no serial, no LLDP table and no MAC table** in the protocol.
  The controller's device serial is the switch's MAC, which is why an
  adopted record shows the MAC twice. Topology placement is therefore not
  modelled; do not invent an `uplink` string to paper over it.
- **Counters are good/bad packets only** (TLV 16384): no byte, dropped or
  multicast counters. `Counters` stays partly zero by design.
- **`media` is fixed at `MediaCopper1G`** and names are synthesised
  (`Port<N>`); the protocol reports neither port names nor media type.
- **Read-only.** No `set` opcode is implemented. A write path needs a capture
  of the vendor utility's own set datagram first — the TLV shapes for writes
  are not the read shapes, and a guessed write on a live switch is a
  production change.
- **Fixture:** `docs/fixtures/tplink-easysmart-1.1.2/replies.json`, scrubbed
  by `scripts/sanitize-tplink-easysmart.py` (MAC TLVs and IPv4 TLVs only;
  model/firmware kept). Scrubbing the shipped fixture again is a no-op, so a
  fixture that changes under the script is a bug in the fixture.
- **Adoption is verified**, read-only, on Network 10.6.109 as `US8`: inform
  404 → adopt → `system_cfg` → `CONNECTED`, and the controller's record gains
  `adopted: true` with an 8-entry `port_table`. `system_cfg` is followed but
  never written back.
