#!/usr/bin/env python3
"""Scrub identifying values from captured ArubaOS (MAS) CLI output.

Keeps structure, column positions and field widths intact so the driver's
parsers are tested against real output: a table cell is rewritten in place,
padded to the width of what it replaces, and never with a shorter string.

Rewritten, consistently for one run: MAC addresses (into 02:00:00:xx:00:00,
the 16-character truncated forms included), serial numbers (SSJ and zeros,
the original's length), device names -- interface descriptions, the hostname
and LLDP system names -- as host-N, VLAN descriptions as vlan-<id>, and IPv4
addresses into 192.0.2.0/24 where an address field holds one (version
strings that merely look like addresses, such as 7.4.1.10, are left alone).
Lines carrying a credential or a community string are replaced by a `!`.

Usage: scripts/sanitize-aruba-mas.py <source-dir> <fixture-dir>

<source-dir> holds the captures as they were captured (<slug>.txt, the first
line the echoed command); <fixture-dir> receives the scrubbed copies under
the driver's fixture names. Captures a test reads together must be scrubbed
in one invocation, or the same real MAC comes out as two placeholders.
"""
import ipaddress
import os
import re
import sys

FILES = {
    "version": "show-version.txt",
    "hostname": "show-hostname.txt",
    "inventory": "show-inventory.txt",
    "iface": "show-interface.txt",
    "istat": "show-interface-status.txt",
    "xcvr": "show-interface-transceivers.txt",
    "vlan": "show-vlan.txt",
    "trunk": "show-trunk.txt",
    "macs": "show-mac-address-table.txt",
    "lldp": "show-lldp-neighbor.txt",
    "stp": "show-spanning-tree.txt",
    "ipbrief": "show-ip-interface-brief.txt",
    "route": "show-ip-route.txt",
    "arp": "show-arp.txt",
    "mem": "show-memory.txt",
    "cpu": "show-cpu.txt",
    "poe": "show-poe.txt",
    "runcfg": "show-running-config.txt",
}

MAC_RE = re.compile(r"(?:[0-9a-f]{2}:){4,5}[0-9a-f]{1,2}\b|\b[0-9a-f]{4}\.[0-9a-f]{4}\.[0-9a-f]{4}\b", re.I)
IP_RE = re.compile(r"(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])")
SERIAL_RE = re.compile(r"\b[A-Z]{2,3}\d{7,12}\b")
PORTNAME_RE = re.compile(r"^(?:GE\d+/\d+/\d+|MGMT)$")

macs, ips, ipv6s, names, serials, profiles = {}, {}, {}, {}, {}, {}


def pad(s, tok):
    """s padded with spaces to at least the width of the value it replaces."""
    return s + " " * max(0, len(tok) - len(s))


def map_mac(tok):
    """The placeholder is 02:00:00:00:00:NN (0200.0000.00NN in the dotted
    form the CLI also prints), the counter last: scripts/check-site-info.sh
    allows only those two shapes, and the same real MAC must come out the
    same in both forms."""
    key = re.sub(r"[^0-9a-f]", "", tok.lower())
    if not key.strip("0"):
        return tok
    if key not in macs:
        macs[key] = len(macs) + 1
    nib = "0200000000" + "%02x" % (macs[key] % 256)
    out, h = [], 0
    for ch in tok:
        if ch in ".:":
            out.append(ch)
        else:
            out.append(nib[h % len(nib)])
            h += 1
    return "".join(out)


IPV6_LL_RE = re.compile(r"\bfe80:(?:[0-9a-f]{0,4}:){0,6}[0-9a-f]{0,4}\b", re.I)


def map_ipv6(tok):
    """A link-local whose interface id is EUI-64 carries the port's real MAC
    (xxff:fexx:xxxx): a MAC in another spelling. Renumbered as fe80::N, the
    form scripts/check-site-info.sh allows."""
    key = tok.lower()
    if key not in ipv6s:
        ipv6s[key] = len(ipv6s) + 1
    return "fe80::%x" % ipv6s[key]


def map_ip(s):
    try:
        ip = ipaddress.ip_address(s)
    except ValueError:
        return s
    if ip.is_loopback or ip.is_multicast or ip.is_unspecified or str(ip).startswith("255."):
        return s
    if s not in ips:
        ips[s] = str(ipaddress.ip_address("192.0.2.0") + len(ips) + 1)
    return pad(ips[s], s)


def map_name(s):
    """s's placeholder. A truncated form (show interface status cuts a
    description at its column width) takes the placeholder of the name it is
    a prefix of."""
    s = s.strip()
    if not s:
        return s
    if s in names:
        return names[s]
    for real, ph in names.items():
        if real.startswith(s):
            return ph
    names[s] = "host-%d" % (len(names) + 1)
    return names[s]


def map_profile(s):
    """A switching-profile's name: site naming (a gateway vendor, a
    hypervisor) leaks the topology even though it is not a hostname."""
    s = s.strip()
    if s in ("default", "access", "ap", "storage", "uplink"):
        return s
    if s not in profiles:
        profiles[s] = "profile-%d" % (len(profiles) + 1)
    return profiles[s]


def map_serial(s):
    if s not in serials:
        serials[s] = ("SSJ" + "0" * len(s))[: len(s)]
    return serials[s]


PSUSERIAL_RE = re.compile(r"^(\s*Power Supply Serial #\s*:\s*)(\S+)")


def scrub_psuserial(line):
    """The PSU's own serial number sits in a line of its own; its format
    (letters and digits interleaved) is not the switch serial's."""
    m = PSUSERIAL_RE.match(line)
    if not m:
        return line
    return m.group(1) + map_serial(m.group(2))


def scrub_macs(line):
    return MAC_RE.sub(lambda m: map_mac(m.group(0)), line)


def scrub_ipv6(line):
    return IPV6_LL_RE.sub(lambda m: map_ipv6(m.group(0)), line)


def scrub_serials(line):
    return SERIAL_RE.sub(lambda m: map_serial(m.group(0)), line)


def column_map(header, names_wanted):
    """Column start offsets, read off a table's own header line."""
    out = {}
    for n in names_wanted:
        i = header.find(n)
        if i < 0:
            return None
        out[n] = i
    return out


def cell_bounds(starts, order, name):
    i = order.index(name)
    lo = starts[name]
    hi = starts[order[i + 1]] if i + 1 < len(order) else None
    return lo, hi


def rewrite_column(lines, order, name, fn):
    """Rewrite one column of every block of a fixed-column table, in place.

    The cell keeps its width: fn's value is padded to what it replaces, so
    the columns after it do not move."""
    for i, line in enumerate(lines):
        if not line.startswith(order[0]) or name not in line:
            continue
        starts = column_map(line, order)
        if starts is None:
            continue
        lo, hi = cell_bounds(starts, order, name)
        for j in range(i + 1, len(lines)):
            row = lines[j]
            if not row.strip() or row.startswith(order[0]):
                break
            if row.startswith("----"):
                continue
            raw = row[lo:hi] if hi is not None else row[lo:]
            val = raw.strip()
            new = fn(val)
            if new == val:
                continue
            col = pad(new, raw.rstrip())
            lines[j] = row[:lo] + col + row[lo + len(col) :]
    return lines


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    src, dst = sys.argv[1], sys.argv[2]
    os.makedirs(dst, exist_ok=True)

    raw = {}
    for slug in FILES:
        with open(os.path.join(src, slug + ".txt"), "rb") as f:
            text = f.read().decode("utf-8", "replace")
        text = text.replace("\r\n", "\n").replace("\r", "\n")
        lines = text.split("\n")
        if lines and lines[0].startswith("show "):
            lines = lines[1:]
        raw[slug] = lines

    # Descriptions first, from the running config (the switch's own copy) and
    # from show interface, so one device keeps one placeholder everywhere.
    for line in raw["runcfg"]:
        m = re.match(r'^\s*description\s+"(.*)"\s*$', line)
        if m and not PORTNAME_RE.match(m.group(1).strip()):
            map_name(m.group(1))
    for line in raw["iface"]:
        m = re.search(r"Interface is (.+), Address is ", line)
        if m and not PORTNAME_RE.match(m.group(1).strip()):
            map_name(m.group(1))
    for line in raw["hostname"]:
        m = re.match(r"^Hostname is (\S+)$", line)
        if m:
            map_name(m.group(1))

    out = {}
    for slug, lines in raw.items():
        new = []
        for line in lines:
            if re.match(r"^\s*snmp-server\b|^mgmt-user\b", line):
                new.append("!")
                continue
            new.append(scrub_ipv6(scrub_macs(scrub_serials(scrub_psuserial(line)))))

        if slug == "hostname":
            new = [re.sub(r"^Hostname is (\S+)$", lambda m: "Hostname is " + map_name(m.group(1)), l) for l in new]

        if slug == "iface":
            def desc(line):
                m = re.search(r"(Interface is )(.+)(, Address is )", line)
                if not m:
                    return line
                d = m.group(2)
                if PORTNAME_RE.match(d.strip()):
                    return line
                return line[: m.start(2)] + pad(map_name(d), d) + line[m.end(2) :]
            new = [desc(l) for l in new]

        if slug == "istat":
            rewrite_column(new, ["Port", "Name", "Status", "Vlan", "Duplex", "Speed", "Type"], "Name", map_name)

        if slug == "lldp":
            rewrite_column(new, ["Local Intf", "Chassis ID", "Capability", "Remote Intf", "Expiry (Secs)", "System Name"], "System Name", map_name)

        if slug == "vlan":
            for i, line in enumerate(new):
                m = re.match(r"^(\d+)\s+(\S+)\s{2,}(.*)$", line)
                if m:
                    name = "vlan-%s" % m.group(1)
                    new[i] = m.group(1) + " " * (6 - len(m.group(1))) + pad(name, m.group(2)) + "  " + m.group(3)

        if slug in ("ipbrief", "route", "arp", "xcvr"):
            new = [IP_RE.sub(lambda m: map_ip(m.group(0)), l) for l in new]

        if slug == "runcfg":
            cfg, vlan = [], None
            for line in new:
                m = re.match(r'^(hostname\s+)"?([^"\s]+)"?\s*$', line)
                if m:
                    cfg.append('hostname "%s"' % map_name(m.group(2)))
                    continue
                m = re.match(r'^(\s*vlan\s+)"?(\d+)"?\s*$', line)
                if m:
                    vlan = m.group(2)
                    cfg.append('%s"%s"' % (m.group(1), vlan))
                    continue
                if re.match(r'^\S', line):
                    vlan = None
                m = re.match(r'^(\s*description\s+)"(.*)"\s*$', line)
                if m:
                    if vlan is not None:
                        cfg.append('%s"vlan-%s"' % (m.group(1), vlan))
                    elif not PORTNAME_RE.match(m.group(2).strip()):
                        cfg.append('%s"%s"' % (m.group(1), map_name(m.group(2))))
                    else:
                        cfg.append(line)
                    continue
                m = re.match(r'^(\s*ip address\s+)(\S+)(\s+)(\S+)\s*$', line)
                if m:
                    cfg.append(m.group(1) + map_ip(m.group(2)).rstrip() + m.group(3) + m.group(4))
                    continue
                m = re.match(r"^(\s*ntp server\s+)(\S+)(.*)$", line)
                if m:
                    cfg.append(m.group(1) + map_ip(m.group(2)).rstrip() + m.group(3))
                    continue
                m = re.match(r'^(\s*(?:\S+-profile\s+)?switching-profile\s+)"([^"]*)"\s*$', line)
                if m:
                    cfg.append('%s"%s"' % (m.group(1), map_profile(m.group(2))))
                    continue
                cfg.append(line)
            new = cfg

        out[slug] = "\n".join(new)

    for slug, text in out.items():
        with open(os.path.join(dst, FILES[slug]), "w") as f:
            f.write(text if text.endswith("\n") else text + "\n")
    print("macs %d, ips %d, ipv6 %d, names %d, serials %d" % (len(macs), len(ips), len(ipv6s), len(names), len(serials)))


if __name__ == "__main__":
    main()
