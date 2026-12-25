# Aruba Mobility Access Switch driver (`aruba-mas`)

An Aruba S2500 running ArubaOS 7.4, presented to a UniFi Network controller
as a 28-port PoE switch (`USWED72`: 24 `10/100/1000Base-T` with PoE plus 4
`SFP+`). **Read-only**: the driver sends `show` commands and nothing else,
and the device entry must carry `control: {ports: "off"}`.

Written and verified against **ArubaOS 7.4.1.10** on an S2500-24P
(`ArubaS2500-24P`), 2026-12-23. Scrubbed captures of every command the
driver runs are in [`docs/fixtures/aruba-mas-7.4.1/`](../fixtures/aruba-mas-7.4.1).

## 0. Why the CLI and not SNMP

SNMP on this build was measured first and is not enough: `dot1qPvid` is not
served at all (per-port VLANs are unobtainable), `dot1qVlan*Ports` is a
20-octet bitmap that cannot express ports 161-164 (the SFP+ cages, bridge
port 161-164), the LLDP remote table comes back truncated to a few characters
or empty, and there is no STP, PoE, fan, temperature or optic data anywhere.
The CLI reports all of it, so the driver is one SSH session per poll.

The same build offers no SSH exec channel and only legacy algorithms
(`ssh-rsa` host key, `diffie-hellman-group14-sha1`, `aes128/256-cbc`), so the
transport is a pty shell driven by its prompt. The session stays open across
polls and is redialled when it drops.

## 1. Configuration

```yaml
  - name: aruba-1
    driver: aruba-mas
    ssh: admin@192.0.2.12
    password_env: ARUBA_PASSWORD
    model: USWED72
    uplink_port: 5
    options:
      known_hosts: /etc/disunified/ssh/known_hosts   # default ~/.ssh/known_hosts
      descriptions: "on"                              # correct from LLDP; default on
    control:
      ports: "off"
```

| Key | Meaning |
|---|---|
| `ssh` | `user@host[:port]`. Password authentication only; ArubaOS 7 accepts nothing else. |
| `password_env` / `password` | The login password. `enable` asks for it again, and the driver answers with the same string. |
| `model` | `USWED72` (28 ports). `auto` cannot pick it — the driver reports no layout model code — so name it. |
| `uplink_port` | The front-panel port index (1-28) the controller marks as the uplink. See §3. |
| `options.known_hosts` | `known_hosts` file the switch's host key is verified against (default `~/.ssh/known_hosts`). Seed it with `ssh-keyscan -t rsa <switch>`. |
| `options.descriptions` | `"off"` keeps the driver out of the switch's configuration. On (the default) it rewrites a port's `description` when LLDP disagrees with it — see §5. |
| `control.ports` | Must be `"off"`: the driver writes no port settings, so the controller is not offered any. Descriptions are the one thing it writes, and only from LLDP (§5). |

The login user needs to be able to `enable`. The driver runs `no paging`
after `enable`; beyond that it sends `show` commands and, only when a
description needs correcting, one config-mode edit (§5).

## 2. What is read

One session, 18 commands:

```
show version
show hostname
show inventory
show interface
show interface status
show interface transceivers
show vlan
show trunk
show mac-address-table
show lldp neighbor
show spanning-tree
show ip interface brief
show ip route
show arp
show memory
show cpu
show poe
show running-config
```

`show interface` alone carries the counters, duplex/speed, MTU, link flaps
and PoE state of every port, so `show interface counters` is not run.

| Reported | From |
|---|---|
| Vendor / model / version / uptime / memory | `show version`, `show inventory` |
| Serial | `show inventory` (`SC Serial #`) — the driver passes only the MAC, so the controller sees the MAC's hex as every UniFi device does |
| System MAC | `show inventory` HW MAC range start |
| Hostname | `show hostname` |
| Timezone, NTP servers | `show running-config` (`clock timezone`, `ntp server`) |
| Addresses | `show ip interface brief` (the management address sits on a VLAN interface) |
| MGMT port | `show ip interface brief`'s `mgmt` row, reported as the out-of-band interface |
| CPU, memory | `show cpu`, `show memory` |
| Temperatures | `show inventory` sensor block; `CPU Temp` is the reported temperature |
| PSU | `show inventory`: presence, 580 W capacity, serial, part number, its two temperature sensors and two tachometers |
| PoE draw | `show poe` (`Total Power Usage`), reported as the power draw |
| STP mode, priority, root | `show spanning-tree` |
| MAC table | `show mac-address-table` (its VLAN column is **decimal**) |
| Per port: state, description, MAC, duplex/speed, MTU, flaps, counters, PoE, STP role/state, VLAN | `show interface`, `show interface status`, `show trunk`, `show vlan`, `show spanning-tree` |
| Optic identity | `show interface transceivers` |
| LLDP neighbour | `show lldp neighbor` |

## 3. The uplink

The uplink is the port the topology view draws towards the rest of the
network. The driver's default is the first LLDP neighbour that is both a
bridge and a router — which, on a site whose gateway sends no LLDP, is a
hypervisor. Set the device's `uplink_port:` to the port that leads to the
gateway.

## 4. Known limits

- **LLDP chassis IDs are truncated.** The CLI truncates a MAC chassis ID to
  16 characters (`a8:b8:e0:01:9d:5`), which cannot distinguish `…:5d` from
  `…:5e`. The driver reports a chassis ID only when all six octets survive;
  the neighbour's name and remote-port id still identify it. Chassis-ID
  neighbours that are not MACs (a name, an interface) survive intact.
- **Fans are RPM-only.** `show inventory` reports tachometers, never the
  speed percentage the controller's fan model takes, so the driver claims no
  fans (`has_fan: false`); the PSU's own tachometers travel in its PSU row.
- **No PSU output watts.** The switch reports a capacity and PoE draw, not
  what the supplies deliver, so the PSU's `output` is 0 and the controller's
  "power consumption" is the PoE total.
- **No MAC table capacity.** ArubaOS 7 never states the FDB size.
- **No FEC, no optic alarm bits.** The S2500 runs no forward error correction
  and reports no per-module receive/transmit alarm.
- **No default gateway.** A switch with no `ip default-gateway` and no
  default route reports no gateway (ARP is still reported).
- **Port settings are not written.** `control.ports: "off"` is required.
  Descriptions are the sole exception, written from LLDP (§5).

## 5. Descriptions, and why the driver writes them

The switch's own `description` is the source of truth for a port's name, and
the UniFi view is read-only: nothing in the controller can rename a port. So
the driver maintains the descriptions itself, comparing each port with the
neighbour LLDP reports there and rewriting the description when the two
disagree.

A description **agrees** when it contains the neighbour's short name — the
first label of its advertised system name — case-insensitively. An operator's
annotation around that name therefore survives:

| description | LLDP system name | result |
|---|---|---|
| `Drogon01 10GBE` | `drogon01.gravyflex.ca` | kept |
| `crow.got.com` | `Crow` | kept |
| `Drogon04 \| PP4` | `drogon04.gravyflex.ca` | kept |
| `drogron02` | `drogon02.gravyflex.ca` | rewritten |
| none (the generated `GE0/1/2`) | `drogon02.gravyflex.ca` | rewritten |

A port with **no** LLDP neighbour is never touched: silence is not evidence
that a description is wrong, and on a hand-managed switch the description is
often the only record of what is plugged in. Nor does a repeated name mean
staleness — a host with two NICs legitimately labels two ports.

The write is a config-mode edit and a save, and happens only on an actual
change:

```
configure terminal
interface gigabitethernet "0/1/2"
description "drogon02.gravyflex.ca"
exit
exit
write memory
```

ArubaOS applies a description immediately but keeps it only after
`write memory`. A failed write leaves the port as it was and stops the batch;
the next poll retries.

The corrected name must reach the controller in the same cycle, because the
port's UniFi name is drawn from the description: the snapshot lists the
rewritten ports (`Snapshot.Described`), the inform loop provisions again from
it (`OnDescribed`), and the driver's `DefaultPortNames` offers the *replaced*
description as a default name of its own — otherwise the provisioner would
take the controller's stale override for an operator's label and keep it.

## 6. Run against the real switch

`disunified -collect-once -driver aruba-mas -device-ssh admin@<switch>` with
the password in `DUI_DEVICE_PASS` prints the snapshot and the suggested model
without informing. On the switch this driver was written for, the fallback
uplink above resolves to a hypervisor port, which is exactly why the
`uplink_port:` key exists.

The transport has its own tests (`ssh_test.go`): an in-process switch that
accepts password auth only, asks for the password on `enable`, refuses an
unknown command, drops the session (the driver redials once) and rejects both
a wrong password and an unknown host key.

## 7. Fixtures and tests

`docs/fixtures/aruba-mas-7.4.1/` holds one file per command, named as
`docs/adding-a-device.md` prescribes (spaces to `-`, `/` to `_`). The
sanitiser rewrites site addresses, MACs, serials, hostnames and VLAN
descriptions to the repo's scrub vocabulary while preserving the CLI's fixed
column widths, because the table parsers read by header offset.

`internal/drivers/aruba-mas/fixture.go`'s `FixtureTransport` serves them to
the real collector; `collector_test.go` asserts the parsed shape;
`internal/device/contract_aruba_test.go` holds the payload to the same wire
contract as a real UniFi switch inform.
