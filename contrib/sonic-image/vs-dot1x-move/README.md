# The run-time VLAN move of 802.1X's hold VLAN on a lab VS (docs/drivers/sonic.md §11.26.15)

Run on the kit's VS (the build-VM recipe in `contrib/sonic-image/README.md`), as admin, with
disunified-l2d installed by hand as the driver installs it. Nothing here is saved; nothing leaves the VM.

- `setup.sh`: a host namespace `h` behind Ethernet8 (eth3) and a LAN namespace `lan` behind
  Ethernet16 (eth5); Vlan4094 (Default, untagged on Ethernet16), Vlan200 (tagged on Ethernet16) and
  Vlan4093 (the hold VLAN, Ethernet8 untagged) in CONFIG_DB. `config vlan add 4092` makes the anchor.
- `move.py in-first|out-first|back|anchored <port> <from vids> <untagged vid> [tagged vid...]`: one move
  through APPL_DB (ProducerStateTable) and the kernel bridge, CONFIG_DB untouched; prints each change
  of the port's PVID, bridge port, members and STP ports in ASIC_DB, sampled every 10 ms.
- `state.py [port]`: the port's VLANs in CONFIG_DB, APPL_DB, ASIC_DB and the kernel on one line.
- `probe.sh`: the LAN pings h in Default and in VLAN 200; counts the ARP h hears.
- `events.sh`, `events2.sh`: what might undo a move (vlanmgrd, portmgrd, a link flap, l2d, a swss restart).
- `record.sh`: all of it in one run: `docs/fixtures/sonic-vs-igmp-202511.20261101-de9675d44/dot1x-vlan-move-20261201.txt`.
