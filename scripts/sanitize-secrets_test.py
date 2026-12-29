#!/usr/bin/env python3
"""The scrub scripts on values no committed capture has (they would not be
committed): made-up secrets, places and names under keys the controller and EOS
use, each of which must be gone from the output, and values beside them that
must stay.

  scripts/sanitize-secrets_test.py
"""
import json
import os
import subprocess
import sys
import tempfile

here = os.path.dirname(os.path.abspath(__file__))
MARK = 'Made' + 'Up' + '17'
MAIL = 'someone' + '@' + 'corp-mail.org'
fails = 0


def scrub(script, name, text):
    with tempfile.TemporaryDirectory() as d:
        p = os.path.join(d, name)
        with open(p, 'w') as f:
            f.write(text)
        subprocess.run([sys.executable, os.path.join(here, script), p], check=True, stdout=subprocess.DEVNULL)
        with open(p) as f:
            return f.read()


def check(what, ok, out):
    global fails
    if not ok:
        fails += 1
    print('%s: %s%s' % ('ok' if ok else 'FAIL', what, '' if ok else '\n' + out))


keys = ['x_adopt_password', 'x_ssh_password', 'x_passphrase', 'x_api_token', 'x_wireguard_private_key', 'x_anything',
        'radius_secret', 'wpa_psk', 'key', 'essid', 'isp_name', 'city', 'snmp_location']
rec = {k: MARK for k in keys}
rec.update(email=MAIL, note='tell ' + MAIL, latitude=12.34, longitude=-56.78, tokens=[MARK])
out = scrub('sanitize-controller.py', 'record.json', json.dumps(rec))
check('controller: secrets, places and names are gone', MARK not in out and MAIL not in out and '12.34' not in out and '56.78' not in out, out)
keep = {'keepalive': 'on', 'credential_caps': 3, 'state': 'connected', 'key': 'NETWORK_LOOP_DETECTED_BY'}
out = scrub('sanitize-controller.py', 'record.json', json.dumps(keep))
check('controller: what is no secret stays', json.loads(out) == keep, out)

lines = ['snmp-server community %s ro', 'radius-server host 192.0.2.1 key 7 %s', 'enable secret sha512 %s',
         'username bob privilege 15 secret sha512 %s', 'neighbor 192.0.2.1 password 7 %s', 'description %s to the rack', 'name %s']
kept = ['name default', 'ip access-list DUI', 'spanning-tree mode rstp']
out = scrub('sanitize-arista-eos.py', 'running.json', json.dumps({'cmds': {l % MARK if '%s' in l else l: None for l in lines + kept}}))
check('EOS JSON: the values inside configuration lines are gone', MARK not in out, out)
check('EOS JSON: the other lines stay', all(json.dumps(l) in out for l in kept), out)
out = scrub('sanitize-arista-eos.py', 'running.txt', ''.join('   ' + (l % MARK if '%s' in l else l) + '\n' for l in lines + kept))
check('EOS text: the same', MARK not in out and all('   ' + l + '\n' in out for l in kept), out)
sys.exit(1 if fails else 0)
