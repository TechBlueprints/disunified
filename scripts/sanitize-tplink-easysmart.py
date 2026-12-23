#!/usr/bin/env python3
"""Scrub a TL-SG108E Easy Smart capture into the fixture that
internal/drivers/tplink-easysmart/fixture.go replays.

The capture is JSON: top-level "switch_mac"/"host_mac" (12 hex digits, no
separators) and "replies", each reply a list of TLVs whose "hex" field is the
reply's value. Only the identity block carries identifying data, so only these
are rewritten:

  TLV 3  MAC (6 bytes)          -> a consistent mapping into 02:00:00:xx:xx:xx
  TLV 4  IPv4 address           -> into 192.0.2.0/24
  TLV 5  IPv4 netmask           -> kept (ffffff00 names nothing)
  TLV 6  IPv4 gateway           -> into 192.0.2.0/24
  switch_mac / host_mac         -> the same mapping, 12 hex digits

Every other TLV -- model, firmware, hardware revision, DHCP flag, port count,
port settings, statistics, PVID -- stays byte for byte so the parser sees what
the switch really sent. Values keep their original length; a fixture that
changed a value's length could not carry the one that failed
(docs/wire-shapes.md §1).

Usage: scripts/sanitize-tplink-easysmart.py <in> <out>
"""
import ipaddress
import json
import sys

MAC_TLV = 3
IP_TLVS = (4, 6)  # address, gateway; 5 is a netmask and names nothing
IP_NET = ipaddress.ip_network("192.0.2.0/24")

macs, ips = {}, {}


def map_mac(raw):
    """A 6-byte MAC -> 02:00:00:xx:xx:xx, mapped consistently within a file.

    An address already in the documentation range is kept, so scrubbing an
    already-scrubbed fixture is a true no-op.
    """
    key = raw.hex()
    if key not in macs:
        if key in ("000000000000", "ffffffffffff") or key.startswith("020000"):
            macs[key] = key
        else:
            n = len(macs) + 1
            macs[key] = "020000%02x%02x%02x" % (0x11, n >> 8, n & 0xFF)
    return bytes.fromhex(macs[key])


def map_ip(raw):
    """A 4-byte IPv4 address -> the next 192.0.2.x host, mapped consistently.

    An address already inside 192.0.2.0/24 is kept, so scrubbing an
    already-scrubbed fixture does not move it.
    """
    try:
        address = ipaddress.IPv4Address(raw)
    except ValueError:
        return raw
    if address in IP_NET:
        return raw
    key = str(address)
    if key not in ips:
        ips[key] = str(IP_NET.network_address + len(ips) + 1)
    return ipaddress.IPv4Address(ips[key]).packed


def scrub_value(tlv_type, raw):
    if tlv_type == MAC_TLV and len(raw) == 6:
        return map_mac(raw)
    if tlv_type in IP_TLVS and len(raw) == 4:
        return map_ip(raw)
    return raw


def main():
    src, dst = sys.argv[1], sys.argv[2]
    with open(src, encoding="utf-8") as handle:
        doc = json.load(handle)

    for key in ("switch_mac", "host_mac"):
        value = doc.get(key)
        if isinstance(value, str) and len(value) == 12:
            doc[key] = map_mac(bytes.fromhex(value)).hex()

    for reply in doc.get("replies", {}).values():
        for tlv in reply.get("tlvs", []):
            raw = bytes.fromhex(tlv["hex"])
            tlv["hex"] = scrub_value(tlv["type"], raw).hex()

    with open(dst, "w", encoding="utf-8") as handle:
        json.dump(doc, handle, indent=1)


if __name__ == "__main__":
    main()
