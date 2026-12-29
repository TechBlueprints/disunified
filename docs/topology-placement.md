# How the controller places a bridged device in the topology

What "Parent Device", "Connected To" and the topology map are built from, and
therefore what a bridged device must send — and must *be* — to get a parent.
Learned the hard way twice: the Arista (2026-09-20) and the APC UPS
(2026-09-26). Everything below was verified on Network 10.6.106 and has held through 11.0.104.

## 1. Two separate mechanisms

**Reachability fields** tell the controller *where in the IP network* the
device is. A real device sends, and a bridge must send:

| Key | What it is | Where the bridge gets it |
|---|---|---|
| `connect_request_ip` | the device's own address | the address the bridge dials (`ip:` / `url:`) |
| `netmask` | its mask, dotted | the device (Arista/PDU: its own interface; UPS: the controller's network list, an option overriding; `docs/drivers/apc-ups.md` §14) |
| `gateway_mac` | **the gateway's L2 address as the segment sees it** | the device's ARP table (Arista, PDU) or, for a UPS, the bridge's own neighbour table when the bridge is on that segment (an option overriding) |
| `if_table` | its management interface, named | the device layer renders `eth0` from the uplink port |
| `uplink` | **a string**: the name of that interface, `"eth0"` | the device layer; an object here is silently ignored |

These are necessary. They are not what draws the line to a parent.

**The parent edge** comes from the *upstream UniFi switch*: it reports the
MACs it has learned on each port, and the controller places a device on the
port where the device's MAC appears (for switches, LLDP chassis IDs add to
this). The stored record then carries `uplink.uplink_mac` (the upstream
switch) and `uplink.uplink_remote_port`. A record with the reachability
fields but no `uplink_mac` is exactly a device the controller cannot find on
any port.

## 2. What follows for a bridged device

- **Its reported MAC must be a MAC the LAN actually sees.** The Arista and
  the PDU report their real MACs and are placed on the port that sees them.
  The UPS, adopted under a **synthetic** locally-administered MAC (so the
  real port's client record and DHCP reservation survive), sends every
  reachability field correctly — verified field by field in the controller's
  own record — and is never placed: no switch has ever seen that MAC.
  `gateway_mac` was wrong at first and was fixed to the segment's real
  address (`…:a4`, not the controller's listed device MAC `…:a3`); that
  changed nothing, which is what eliminated it as the cause. **Re-adopted
  under the real MAC the same day: `uplink_mac` was set 20 s after
  CONNECTED** -- `access` port 24, where the cable goes. Same payload, same
  fields; only the MAC changed.
- **…or a MAC one of our own bridged switches reports (2026-11-02,
  Network 10.6.109).** "Seen" means *reported by an adopted switch*, not
  learned in hardware: a stub device under a locally administered MAC with
  no other trace on the LAN (no ARP entry, lease or client record) was
  placed within 30 s of CONNECTED on the port where a bridged switch's
  inform listed it (`children:`, `docs/install.md` §3) -- on a port that
  was down, with the parent's own address as its `connect_request_ip`.
  **Either entry places it on its own:** the port's LLDP neighbour
  (chassis id = the MAC; `uplink_source: lldp_downlink`, the controller's
  preference; the parent's record lists it in `downlink_lldp_macs`) or the
  port's MAC table (`uplink_source: legacy` / `legacy_only_sta`; listed in
  the parent's `downlink_table`). And a placement **outlives the report**:
  with both entries gone the device stayed placed (`last_uplink` kept) for
  as long as it was watched. So the UPS's synthetic MAC failed only
  because nothing reported it, not because it was synthetic. The run is
  `docs/breakout-lag.md` §6.7, the records
  `docs/fixtures/controller-10.6.109/rest-device-flexxg-placement.json`.
- **A second report on the same upstream moves the uplink, and a down
  port then takes the device offline (Network 11.0.99, 2026-11-25).** A
  breakout lane of the DX010, which announced the DX010's own chassis id,
  sat in a port of the gateway for ten minutes. The controller moved the
  DX010's uplink to that port, though the DX010's own report still named
  its real local port. Once the lane was pulled the record read `PORT_DOWN`
  on that port, `state 0`, while every inform was answered and config
  still reached the switch. A fresh LLDP sighting on the real ports did not
  move it back; the next provision of the device did (once). So a device
  must never announce itself on a port it does not uplink through: the
  parents' lanes of a lane switch only receive (`docs/drivers/breakout.md`
  §16.19).
- **The address must be in-band**, behind the same port the MAC is seen on.
  An OOB management address puts the IP behind one switch and the identity
  behind another, and the controller places nothing (the Arista lesson,
  `docs/adding-a-device.md` §2c).
- **A device-side `lldp_table` does not substitute** for being seen. "Port N"
  LLDP port IDs and neighbour keys inside `uplink` were tried on the Arista
  and ruled out; the fix was the uplink string plus reachability plus a MAC
  the aggregation switch sees.

## 3. The trade the UPS makes, and how to undo it

Adopting under the real MAC (`options: mac`) places the device on the switch
port that carries it — and **deletes the unit's client record, its fixed-IP
reservation and its client DNS name** (the PDU lost its address this way the
morning after). Nothing can push an address onto the UPS (Modbus carries no
IP configuration), so the address is then held only by the DHCP server's
habit of re-leasing the same address to the same MAC — reliable in practice
until the lease database is reset — and by the operator updating `url:` if it
ever moves. The bridge's start retry rides out a move until then.

The controller exposes **no** address for an adopted device's real MAC
afterwards -- not in `stat/sta`, not in the v2 active-clients list even with
UniFi devices included, and there is no lease endpoint -- so "read the new
address back from the controller" is not available; it only knows the address
the device reports. Discovery has to come from the LAN (the bridge host's
neighbour table, on the same segment) or from a DNS name the gateway keeps
for the lease.

To switch: forget the device in the controller with **`cmd/sitemgr`**
`{"cmd":"delete-device","mac":<exact MAC>}` -- not `cmd/devmgr`, which
answers `rc: ok` to that command and deletes nothing (it answers ok to any
command name; only a recorded effect proves anything) -- then
back up and remove `state/<name>/device.json`, set `options: mac` to the
real port's address, restart; the device is pending within seconds (the UPS
saw one 404, no 400s), `cmd/devmgr adopt` by exact MAC completes the
handshake in ~10 s. Never adopt by "Adopt All": a stray device may be pending.

## 4. How to verify, without the UI

```
stat/device[mac=<bridged mac>].uplink.uplink_mac        # set => placed
stat/device[mac=<bridged mac>].uplink.uplink_remote_port
stat/device[mac=<bridged mac>].uplink.uplink_source      # lldp_downlink | legacy | legacy_only_sta: which report placed it
stat/device[mac=<parent>].downlink_lldp_macs / .downlink_table   # the children the parent's LLDP / MAC tables place
stat/device[mac=<bridged mac>].gateway_mac              # what it stored, vs what you sent
stat/sta[mac=<real mac>].sw_mac / .sw_port              # where the LAN actually sees the real port
```

If `uplink_mac` is empty after two inform cycles and the reachability fields
read back correctly, the MAC is not being seen; nothing else in the payload
will fix that.

## 5. A gateway filed under a switch (the controller's doing, no report of ours)

Seen on Network 11.0.99 to 11.0.104 between a real UniFi gateway and a real
UniFi switch joined by a three-port LACP aggregate. No bridged device was in
the chain, so check this before suspecting a driver when the map roots at the
wrong device.

- **What it looks like.** The gateway's record gains `uplink.uplink_mac` =
  the switch, `uplink_remote_port` = a member of the switch's aggregate that
  is not its primary port, `uplink_source: lldp_downlink` and a
  `parent_device`. The switch lists the gateway in `downlink_lldp_macs`
  while its own uplink is still, correctly, the gateway. The v2 topology
  (`/proxy/network/v2/api/site/<site>/topology`) keeps one edge between the
  two, switch -> gateway, so the map draws the switch as the root with the
  ISP above it and the gateway as one of its children.
- **What sets it.** The controller drops the switch's uplink edge
  (`server.log`: `WARN topology - removed topology link <child> -> <parent>`)
  while a non-primary member still lists the gateway by LLDP. Seen after a
  restart of the switch, and after a port save that bounced the aggregate's
  primary port. A reboot of the gateway did not set it, and neither did
  weeks with all three members up.
- **What clears it.** Take the non-primary members down and leave the
  primary up: about 100 s after the switch lists the gateway on its uplink
  port only, the parent is gone, and it stays gone when the members come
  back. A restart of the Network application keeps the wrong parent. It
  returns at the next event of the kind that set it.
- **For a bridged switch.** One with an aggregate to the gateway reports the
  same shape (the gateway by LLDP on every member). That has not caused
  this (one two-port aggregate, over the same weeks). The gateway's
  `uplink_source` and `parent_device` say which device's LLDP table did it.
