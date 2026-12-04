#!/usr/bin/env python3
"""Tests for scripts/sanitize-sonic.py on LLDP neighbours, over the committed
SONiC collector captures (docs/fixtures/sonic-*/).

A UniFi switch's LLDP system description starts with its UniFi name
("<name>, <version>, Rev.N", or the same three parts on three lines), and
that name is not always the entry's system name as written: a capture
scrubbed after the substring mapping still carried it three times
(2026-11-26/27). The test takes a real capture, puts made-up neighbours in
its LLDP section -- names built at run time, so this file passes
check-site-info.sh -- runs the scrub script on it, and requires:

  * no made-up name is left anywhere in the output, in any case;
  * a UniFi-form description reads "<the entry's neighbor-N><rest>", its
    version and revision kept, whether the name in it equals the system
    name, differs from it (case, spaces, a short name against an FQDN), or
    the entry has no system name (then a number of its own, the same one for
    the same name);
  * a description of another form (a Linux host's) stays byte for byte;
  * the script is idempotent: scrubbing its own output, and every committed
    SONiC capture, changes nothing.

  scripts/sanitize-sonic_test.py
"""
import glob
import json
import os
import re
import subprocess
import sys
import tempfile

here = os.path.dirname(os.path.abspath(__file__))
root = os.path.dirname(here)
script = os.path.join(here, 'sanitize-sonic.py')
# Collector runs only (an LLDP section and the end marker): a few other
# tagged captures (chrony, hostapd) were scrubbed otherwise, and a second
# pass renumbers their documentation addresses.
captures = sorted(p for p in glob.glob(os.path.join(root, 'docs', 'fixtures', 'sonic-*', '*.txt'))
                  if re.search(r'^@@@ lldp$', t := open(p).read(), re.M) and re.search(r'^@@@ end$', t, re.M))
base = os.path.join(root, 'docs', 'fixtures', 'sonic-igmp-202511.20261116-6c8eb1cf7', 'collect-fan-die.txt')

# Made-up neighbour names, assembled here so no literal one is in the file.
EX = 'exam' + 'ple'
AGG, LEAF, CORE, EDGE, SPINE = EX + 'agg', EX + 'leaf', EX + 'core', EX + 'edge', EX + 'spine'
DOMAIN = '.' + EX + '.net'
HOST_DESC = 'Debian GNU/Linux 13 (trixie) Linux 6.12.0 #1 SMP x86_64'

# (port, system name or None, system description, the name the description
# must lose). The ones marked "same" expect the description's name to take
# the same neighbor-N as the entry named before them.
ENTRIES = [
    ('Ethernet0', AGG, AGG + ', 4.0.1.995, Rev.6', AGG),                     # equal, comma
    ('Ethernet4', LEAF, LEAF + '\n7.1.26.15869\nRev.3', LEAF),               # equal, newline
    ('Ethernet8', CORE, CORE.upper() + ', 7.2.123, Rev.1', CORE.upper()),    # case differs
    ('Ethernet12', SPINE + DOMAIN, SPINE + '\n6.6.65\nRev.2', SPINE),        # FQDN against short
    ('Ethernet16', EDGE, 'Ex' + 'ample Edge, 6.7.10, Rev.4', 'Ex' + 'ample Edge'),  # spaces dropped
    ('Ethernet20', None, EX + 'Rack One, 7.1.26, Rev.7', EX + 'Rack One'),   # no system name, comma
    ('Ethernet24', None, EX + 'Rack Two\n7.1.26\nRev.7', EX + 'Rack Two'),   # no system name, newline
    ('Ethernet28', None, EX + 'Rack One, 7.1.26, Rev.7', EX + 'Rack One'),   # same unnamed one again
    ('Ethernet32', AGG, HOST_DESC, None),                                    # not UniFi's form
]


def section(text, name):
    m = re.search(r'^@@@ ' + re.escape(name) + r'\n(.*?)(?=^@@@ )', text, re.S | re.M)
    return m.group(1) if m else None


def with_lldp(text, entries):
    body = {}
    for port, name, desc, _ in entries:
        f = {'lldp_rem_chassis_id_subtype': '4', 'lldp_rem_port_id': port, 'lldp_rem_sys_desc': desc}
        if name is not None:
            f['lldp_rem_sys_name'] = name
        body['LLDP_ENTRY_TABLE:' + port] = f
    dump = '{\n' + ',\n'.join(json.dumps(k) + ': ' + json.dumps(body[k], sort_keys=True) for k in sorted(body)) + '\n}\n'
    return re.sub(r'(^@@@ lldp\n)(.*?)(?=^@@@ )', lambda m: m.group(1) + dump, text, count=1, flags=re.S | re.M)


def scrub(work, text, tag):
    src, dst = os.path.join(work, tag + '.in'), os.path.join(work, tag + '.out')
    open(src, 'w').write(text)
    r = subprocess.run([sys.executable, script, src, dst], capture_output=True, text=True)
    if r.returncode != 0:
        raise RuntimeError(f'{tag}: sanitize-sonic.py failed: {r.stderr.strip()}')
    return open(dst).read()


def main():
    fails = []
    if not captures:
        print('FAIL: no SONiC captures found')
        return 1
    with tempfile.TemporaryDirectory() as work:
        planted = with_lldp(open(base).read(), ENTRIES)
        out = scrub(work, planted, 'planted')

        low = out.lower()
        for word in {AGG, LEAF, CORE, EDGE, SPINE, 'ex' + 'ample edge', EX + 'rack', 'rack one', 'rack two'}:
            if word.lower() in low:
                fails.append(f'made-up name {word!r} left in the output')

        lldp = json.loads(section(out, 'lldp'))
        got = {k.split(':', 1)[1]: v for k, v in lldp.items()}
        unnamed = {}
        for port, name, desc, lead in ENTRIES:
            f = got[port]
            if lead is None:
                if f['lldp_rem_sys_desc'] != desc:
                    fails.append(f'{port}: a non-UniFi description changed: {f["lldp_rem_sys_desc"]!r}')
                continue
            if name is None:
                fake = re.match(r'neighbor-\d+', f['lldp_rem_sys_desc'])
                fake = fake.group(0) if fake else '?'
                if unnamed.setdefault(lead, fake) != fake:
                    fails.append(f'{port}: the same unnamed neighbour took {fake}, not {unnamed[lead]}')
                if 'lldp_rem_sys_name' in f:
                    fails.append(f'{port}: a system name appeared: {f["lldp_rem_sys_name"]!r}')
            else:
                fake = f.get('lldp_rem_sys_name', '')
                if not re.fullmatch(r'neighbor-\d+', fake):
                    fails.append(f'{port}: system name not scrubbed: {fake!r}')
            want = fake + desc[len(lead):]
            if f['lldp_rem_sys_desc'] != want:
                fails.append(f'{port}: description {f["lldp_rem_sys_desc"]!r}, want {want!r}')
        named = {got[p]['lldp_rem_sys_name'] for p, n, _, _ in ENTRIES if n is not None}
        if set(unnamed.values()) & named or len(set(unnamed.values())) != len(unnamed):
            fails.append(f'unnamed neighbours share a number: {unnamed} against {sorted(named)}')

        if scrub(work, out, 'again') != out:
            fails.append('scrubbing the scrubbed output changed it')

        for i, path in enumerate(captures):
            text = open(path).read()
            if scrub(work, text, f'capture{i}') != text:
                fails.append(f'{os.path.relpath(path, root)}: a committed capture changes when scrubbed again')

    for f in fails:
        print('FAIL:', f)
    if fails:
        return 1
    print(f'ok: LLDP names scrubbed in {len(ENTRIES)} planted entries; '
          f'{len(captures)} committed SONiC captures unchanged by a second scrub')
    return 0


if __name__ == '__main__':
    sys.exit(main())
