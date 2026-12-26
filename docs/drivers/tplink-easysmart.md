# TP-Link TL-SG108E Easy Smart switch (`tplink-easysmart`)

Presents a TP-Link TL-SG108E V1 "Easy Smart" 8-port gigabit switch to the
controller over the switch's own Easy Smart UDP protocol — the one TP-Link's
Easy Smart Configuration Utility uses. Read-only today: identity, port
state, link, speed, and packet counters.

Verified on TL-SG108E hardware **1.0**, firmware **1.1.2 Build 20141017
Rel.50749** (2026-12-23). Fixture:
[`fixtures/tplink-easysmart-1.1.2/`](../fixtures/tplink-easysmart-1.1.2).

## 0. Why UDP and not the web UI

The switch's HTTP server answers every GET (`/`, `/login.html`, …) with
`501 Not implemented` on this firmware — port 80 is open but serves nothing.
The native protocol works from Linux and is what the Windows utility speaks.
The switch's factory default address sits on its own factory subnet, with
DHCP available; a unit
that has taken a DHCP lease answers on that address.

## 1. Protocol

UDP, switch port **29808**, host port **29809**. The host binds the wildcard
address on 29809 and sends to the switch's unicast address on 29808.

A datagram is a 32-byte big-endian header, then big-endian TLVs
(`uint16 type, uint16 len, value`), then the trailer `ff ff 00 00`. The
whole datagram — header included — is RC4'd with a fixed 256-byte key
(public in `pklaus/smrt` and `janisstreib/tp-link-intercept`; obfuscation,
not security). A port of smrt must copy the key per call: smrt's own
`decode()` mutates it in place.

| Off | Size | Field |
|---|---|---|
| 0 | 1 | version, always 1 |
| 1 | 1 | opcode: 0 discover, 1 get, 2 reply to discover/get, 3 set, 4 reply to set |
| 2 | 6 | switch MAC (zero = any) |
| 8 | 6 | host MAC |
| 14 | 2 | sequence |
| 16 | 4 | error code (0 ok, 7 wrong credentials, 8 access denied, …) |
| 20 | 2 | total length, header and trailer included |
| 22 | 2 | fragment offset |
| 24 | 2 | flags |
| 26 | 2 | token |
| 28 | 4 | checksum (zero) |

**Reads.** A get carries one empty TLV naming the field. The get of TLV 2
returns the whole identity block (TLVs 1–9: model, description, MAC, IP,
netmask, gateway, firmware, hardware, DHCP). A get of TLV 10 returns the
port count; a get of TLV 1, 3–8 alone gets no reply.

**Writes and the token.** A set needs a single-use token read with TLV
2305 (the token comes back in the reply header); the set that follows
carries it in its own header. A set with no token or a spent token is
discarded silently. The username/password TLVs (512/514, NUL-terminated)
in a set are how the switch authenticates the utility — the driver sends
that once at Start and never sends a set that changes configuration.

**Per-port TLVs.** TLVs 4096 (port settings), 16384 (port statistics),
8706 (PVID) and 4608 (trunk) repeat once per port.

| TLV | Layout (per port) |
|---|---|
| 4096 port settings | 7 bytes: `index, state(1=enabled), trunk, speed_cfg, speed_act, flow_cfg, flow_act` |
| 16384 port statistics | 19 bytes: `index, state, link_status`, then `tx_good, tx_bad, rx_good, rx_bad` as big-endian `uint32` |
| 8706 PVID | 3 bytes: `index, pvid` (big-endian `uint16`) |

Link-status codes (web page numbering): 0 link down, 1 auto (only as a
speed setting), 2 10M half, 3 10M full, 4 100M half, 5 100M full,
6 1000M full.

Observed scalars on the reference unit: port count 8; 802.1Q disabled
(`8704 = 00`); MTU VLAN `00 01`; IGMP snooping off; loop prevention off;
port mirror zero; every PVID 1; QoS basic zero. TLV 8707 comes back with a
value of `0x20` on 802.1Q reads; its meaning is not established and the
driver ignores it.

## 2. What the driver collects

- `System`: vendor TP-Link, model (TL-SG108E), MAC, firmware as `Version`,
  hostname (the switch's description field), DHCP flag, gateway, and the
  management address with prefix length from the netmask.
- `Ports`: one per port from the port count, `Port1`…`PortN`, copper 1G,
  present; enabled from the port setting; `Up`, `SpeedMbps`, `FullDuplex`
  from `link_status`; `AutoNeg` from `speed_cfg == 1`, else `AdminSpeed`;
  `Counters.TxPackets/TxErrors/RxPackets/RxErrors` from the four packet
  counters; `VLAN.NativeVLAN` from the PVID.
- `Capabilities()` returns the zero value: no port-level write interface is
  implemented and no feature is claimed. The one write the driver makes is
  the switch's own address (`ApplyAddress`, §5).

Not collected: serial (label-only), MAC table, LLDP (the switch has none),
STP (none), link-change counts, byte counters (the switch keeps packet
counters only), speed capabilities (`SpeedCaps` stays nil — no device
capability query exists in the protocol), flow-control state.

**No traffic rates, by construction.** A controller draws a port's download
graph from `rx_bytes-r`/`tx_bytes-r`, which the bridge derives from
`Counters.RxBytes`/`TxBytes` between informs. TLV 16384 carries four packet
counters and no octet count, so `RxBytes`/`TxBytes` stay zero and the port's
graphs read zero however busy the link is -- on the reference unit port 8 ran
at 1000 Mbps with nothing shown. This is a property of the Easy Smart
protocol, not a gap in the driver: a byte counter would need a TLV the
protocol does not have.

## 3. Config

```yaml
- driver: tplink-easysmart
  url: 192.0.2.93          # host, host:port or udp://host (UDP 29808)
  username: admin
  password: admin          # the switch's web credentials
  options:
    host_mac: 02:00:00:aa:bb:cc   # default: the outbound interface's MAC
    timeout: 3s                   # default 2s
    switch_mac: 02:00:00:11:22:33 # optional reply filter
```

## 4. Not modelled / limits

- **Ports are read-only.** Port enable/disable, speed, VLANs, IGMP snooping,
  loop prevention, mirroring and LAG are all settable with a tokenised set,
  but none is implemented here. Only the address is written (§5).
- **No LLDP, no STP** — a UniFi controller shows the switch without
  neighbours and offers no spanning-tree or loop-protection controls.
- **Uplink** is not marked (`UplinkHint` 0): the switch cannot say which
  port faces the upstream switch.
- **No DNS** in an address write: the protocol's identity block (TLVs 1–9)
  has no DNS field, so `AddressDesired.DNS` is ignored.

## 5. The switch's own address

`ApplyAddress` implements `devicemodel.AddressController`: the controller's
IP Settings are written to the switch, so the address the controller shows is
the address the switch has, and the switch keeps it across a power cycle
(TLV 2304 saves it).

The set is the vendor utility's: a fresh write token (TLV 2305) in the
header, the credentials (TLVs 512/514, NUL-terminated — the utility sends the
password on every change), then the fields, then the save flag. A set needs a
token to be answered at all; one sent with no token or a spent one is
discarded silently, and a duplicate of an accepted set is answered with
error 3.

**TLV 9 (the DHCP flag) must lead the identity block.** Verified on firmware
1.1.2 Build 20141017:

| Set | Result |
|---|---|
| `9,4,5,6` + save | error 0, the address lands |
| `4,5,6,9`, `9,2,4,5,6`, `1..9` ascending, `1..9` descending | error 3 |
| any single identity TLV (1–9) alone | error 3 or no reply |
| no-op sets to 17152, 8192, 4352, 16640, 4608 | error 0 |

That table is the whole point: framing, RC4, token, credentials and the
header's length and flag fields are all confirmed correct by the rows that
return 0, which leaves the identity block's ordering as the only variable.
Error 3 is undocumented; it is the identity block's refusal, not a credential
failure.

The driver refuses a static address it cannot verify is on-link: every dial
after the change is a unicast one, and the driver's own broadcast discovery
would not save an address the bridge cannot route to. Such a refusal is
`AddressDeclined`, so it is asked once rather than every cycle. A DHCP write
is returned as changed with no lease confirmation — the address is confirmed
by the next collect, and the loop logs that the bridge's own `url:` is now
stale.
