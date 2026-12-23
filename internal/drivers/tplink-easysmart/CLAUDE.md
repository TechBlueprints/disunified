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
- **Writes: TLV 9 must lead the identity block, or the set returns error 3.**
  `ApplyAddress` is the only write. The full set is the utility's: fresh token
  (TLV 2305) in the header, credentials (TLVs 512/514) in the payload, the
  fields, then TLV 2304 to save. Verified on the unit: `9,4,5,6` → 0;
  `4,5,6,9`, `9,2,4,5,6`, ascending `1..9`, descending `1..9` → 3; any single
  identity TLV alone → 3 or silence. No-op sets to 17152/8192/4352/16640/4608
  all return 0, which is how framing, RC4, token and credentials were cleared
  as suspects. Error 3 is undocumented: it is the identity block's ordering
  refusal, not a credential failure.
- **A set with no token, or a spent one, is discarded silently** — no reply at
  all. A *duplicate* of an accepted set is answered with 3. So "no reply" and
  "error 3" mean different things; do not merge them.
- **The set's own token must be fresh.** The login reply echoes the token it
  was given, so reusing it for the next set is a spent token. Take a new one.
- **Fixture:** `docs/fixtures/tplink-easysmart-1.1.2/replies.json`, scrubbed
  by `scripts/sanitize-tplink-easysmart.py` (MAC TLVs and IPv4 TLVs only;
  model/firmware kept). Scrubbing the shipped fixture again is a no-op, so a
  fixture that changes under the script is a bug in the fixture.
- **Adoption is verified**, read-only, on Network 10.6.109 as `US8`: inform
  404 → adopt → `system_cfg` → `CONNECTED`, and the controller's record gains
  `adopted: true` with an 8-entry `port_table`. `system_cfg` is followed but
  never written back.
