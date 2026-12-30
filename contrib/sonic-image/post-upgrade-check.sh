#!/usr/bin/env bash
# post-upgrade-check.sh -- is the switch, on the image it runs now, the switch it was?
# For the minutes between the first boot of an image `sonic-upgrade.sh arm` installed
# and `sonic-upgrade.sh confirm`. Run on the switch as admin.
#
#   post-upgrade-check.sh before        on the old image, right before arming or
#                                       rebooting: records the switch's state in
#                                       /host/post-upgrade-check/before.json (/host
#                                       is shared by the images), and this script as
#                                       /host/post-upgrade-check.sh, because
#                                       /home/admin does not come along
#   post-upgrade-check.sh after [secs]  on the new image: reads the same state and
#                                       compares. A switch still settling is read
#                                       again, for up to <secs> (default 240)
#   post-upgrade-check.sh show          the state now, no comparison
#
# Exit status of `after`: 0 every check passed, 1 at least one FAIL (do not confirm;
# `sonic-upgrade.sh rollback`, or let the timer run out), 2 it could not check.
#
# It only reads: SONiC's Redis databases, docker, syslog, /proc. The one thing it
# writes, that copy aside, is its own directory in /host (root's, 0700: before.json holds a copy of
# CONFIG_DB, secrets included). It prints names of rows and fields, never a value of
# CONFIG_DB, and masks the rows whose name is itself a credential.
#
#   FAIL  the switch lacks something it had, or a fault known to break it is there
#   look  not wrong by itself, and worth a look before confirming
#   ok    as before
set -euo pipefail
DIR=${POST_UPGRADE_CHECK_DIR:-/host/post-upgrade-check}
mode=${1:-}
wait=${2:-240}
case "$mode" in before|after|show) ;; *) sed -n '2,/^set -e/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 2 ;; esac
case "$wait" in ''|*[!0-9]*) echo "'$wait' is not a number of seconds"; exit 2 ;; esac
if [ "$mode" = before ] && ! [ "$0" -ef /host/post-upgrade-check.sh ]; then
  sudo install -m 0755 "$0" /host/post-upgrade-check.sh
fi
exec sudo python3 - "$mode" "$DIR" "$wait" <<'PY'
import json, os, re, subprocess, sys, time

mode, DIR, WAIT = sys.argv[1], sys.argv[2], int(sys.argv[3])
BEFORE = os.path.join(DIR, 'before.json')
SECRET_ROWS = ('SNMP_COMMUNITY', 'SNMP_USER')   # the row's name is the credential
SAMPLE = 12                                     # seconds between two counter reads

from swsscommon import swsscommon
_db = {}
def db(name):
    if name not in _db:
        c = swsscommon.SonicV2Connector(use_unix_socket_path=True)
        c.connect(name)
        _db[name] = c
    return _db[name]

def keys(name, pattern):
    return sorted(db(name).keys(getattr(db(name), name), pattern) or [])

def row(name, key):
    return dict(db(name).get_all(getattr(db(name), name), key) or {})

def rows(name, prefix):
    return {k[len(prefix):]: row(name, k) for k in keys(name, prefix + '*')}

def sh(*cmd, timeout=60):
    try:
        p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           stdin=subprocess.DEVNULL, timeout=timeout)
        return p.stdout.decode(errors='replace') if p.returncode == 0 else ''
    except (OSError, subprocess.TimeoutExpired):
        return ''

def natural(s):
    return [int(t) if t.isdigit() else t for t in re.split(r'(\d+)', s)]

def containers():
    out = {}
    fmt = '{{.Name}}\t{{.State.Status}}\t{{.RestartCount}}\t{{.State.StartedAt}}'
    ids = sh('docker', 'ps', '-aq').split()
    for line in sh('docker', 'inspect', '--format', fmt, *ids).splitlines() if ids else []:
        name, status, restarts, started = line.split('\t')
        out[name.lstrip('/')] = {'status': status, 'restarts': int(restarts), 'started': started}
    return out

def process(comm):
    """{pid: [start time in clock ticks since boot, command line]} by program name."""
    out = {}
    for pid in filter(str.isdigit, os.listdir('/proc')):
        try:
            with open('/proc/%s/stat' % pid) as f:
                stat = f.read()
            if stat[stat.index('(') + 1:stat.rindex(')')] != comm:
                continue
            with open('/proc/%s/cmdline' % pid) as f:
                out[pid] = [int(stat[stat.rindex(')') + 2:].split()[19]),
                            f.read().replace('\0', ' ').strip()]
        except (OSError, ValueError):
            pass
    return out

def uptime():
    with open('/proc/uptime') as f:
        return float(f.read().split()[0])

def syslog():
    """This boot's lines: all after the last one the host itself stamped before the boot
    ('2026 Dec 29 16:52:36.954342', local time). A container's lines ('swss#orchagent:')
    do not mark it: 202611's rsyslog prints the sender's own time, and syncd's container
    runs in UTC."""
    boot = time.time() - uptime() - 5
    out = []
    for path in ('/var/log/syslog.1', '/var/log/syslog'):
        try:
            with open(path, errors='replace') as f:
                for line in f:
                    out.append(line.rstrip('\n'))
                    w = line.split(None, 6)
                    if len(w) == 7 and '#' not in w[6].split(':', 1)[0]:
                        try:
                            if time.mktime(time.strptime(line[:20], '%Y %b %d %H:%M:%S')) < boot:
                                out.clear()
                        except ValueError:
                            pass
        except OSError:
            pass
    return out

def error_kinds(log):
    """The lines at error level and above, numbers and names taken out: {kind: count}."""
    kinds = {}
    for l in log:
        m = re.match(r'^\S+ \S+ +\S+ \S+ \S+ (?:ERR|CRIT|ALERT|EMERG) (.*)', l)
        if m:
            k = re.sub(r'\b\d{4}[-/]\d\d[-/]\d\d[T ][\d:.,]+Z?|0x[0-9a-fA-F]+|\b[0-9a-f]{2}(:[0-9a-f]{2}){5}\b|\d+', 'N', m.group(1))[:160]
            kinds[k] = kinds.get(k, 0) + 1
    return kinds

def lane_counters(config):
    """Ports of a split cage (several PORT rows with one index): their receive and
    transmit octets, None where syncd polls no such counter."""
    cages = {}
    for port, f in config.get('PORT', {}).items():
        cages.setdefault(f.get('index', port), []).append(port)
    oids = row('COUNTERS_DB', 'COUNTERS_PORT_NAME_MAP')
    out = {}
    for ports in cages.values():
        if len(ports) < 2:
            continue
        for port in ports:
            c = row('COUNTERS_DB', 'COUNTERS:' + oids[port]) if port in oids else {}
            out[port] = [c.get('SAI_PORT_STAT_IF_IN_OCTETS'), c.get('SAI_PORT_STAT_IF_OUT_OCTETS')]
    return out

def collect():
    config = {}
    for k in keys('CONFIG_DB', '*'):
        table, _, name = k.partition('|')
        if name:
            config.setdefault(table, {})[name] = row('CONFIG_DB', k)
    s = {'config': config, 'containers': containers(), 'orchagent': process('orchagent'),
         'syncd': process('syncd'), 'uptime': uptime()}
    v = sh('sonic-cfggen', '-y', '/etc/sonic/sonic_version.yml', '-v', 'build_version').strip()
    s['version'], s['kernel'] = v or 'unknown', os.uname().release
    s['ready'] = bool(keys('APPL_DB', 'PORT_TABLE:PortInitDone'))
    ports = rows('APPL_DB', 'PORT_TABLE:')
    s['ports'] = {p: {f: ports.get(p, {}).get(f, '') for f in ('admin_status', 'oper_status', 'speed', 'mtu', 'fec')}
                  for p in config.get('PORT', {})}
    s['lags'] = {n: f.get('oper_status', '') for n, f in rows('APPL_DB', 'LAG_TABLE:').items()}
    s['lag_members'] = {n: f.get('status', '') for n, f in rows('APPL_DB', 'LAG_MEMBER_TABLE:').items()}
    s['vlan_members'] = {n: f.get('state', '') for n, f in rows('STATE_DB', 'VLAN_MEMBER_TABLE|').items()}
    s['vlan_modes'] = {n: f.get('tagging_mode', '') for n, f in rows('APPL_DB', 'VLAN_MEMBER_TABLE:').items()}
    s['acl_tables'] = {n: f.get('status', '') for n, f in rows('STATE_DB', 'ACL_TABLE_TABLE|').items()}
    s['acl_rules'] = {n: f.get('status', '') for n, f in rows('STATE_DB', 'ACL_RULE_TABLE|').items()}
    s['mirrors'] = {n: f.get('status', '') for n, f in rows('STATE_DB', 'MIRROR_SESSION_TABLE|').items()}
    # snooping: the VLANs l2mcmgrd handed on, and the static members l2mcd made of
    # CONFIG_DB's (learned groups come and go with the hosts)
    s['l2mc_vlans'] = [k.split(':', 1)[1] for k in keys('APPL_DB', 'L2MC_VLAN_TABLE:*')]
    s['l2mc_groups'] = [k.split(':', 1)[1] for k in keys('APPL_DB', 'L2MC_MEMBER_TABLE:*')]
    s['l2mc_chip'] = len(keys('ASIC_DB', 'ASIC_STATE:SAI_OBJECT_TYPE_L2MC_ENTRY:*'))
    s['stp_ports'] = len(keys('ASIC_DB', 'ASIC_STATE:SAI_OBJECT_TYPE_STP_PORT:*'))
    # what the chip does with each protocol the CPU gets: a trap group of the
    # configuration can take the name of one the new image uses for others
    s['traps'] = {}
    for f in rows('ASIC_DB', 'ASIC_STATE:SAI_OBJECT_TYPE_HOSTIF_TRAP:').values():
        t = f.get('SAI_HOSTIF_TRAP_ATTR_TRAP_TYPE', '').replace('SAI_HOSTIF_TRAP_TYPE_', '')
        s['traps'][t] = f.get('SAI_HOSTIF_TRAP_ATTR_PACKET_ACTION', '').replace('SAI_PACKET_ACTION_', '')
    s['features'] = {n: f.get('state', '') for n, f in config.get('FEATURE', {}).items()}
    s['units'] = {u: sh('systemctl', 'is-active', u).strip() or 'inactive'
                  for u in ('disunified.service', 'disunified-l2d.service', 'disunified-asic-temp.service')
                  if os.path.exists('/etc/systemd/system/' + u) or os.path.exists('/lib/systemd/system/' + u)
                  or os.path.exists('/usr/lib/systemd/system/' + u)}
    addrs = []
    for i in json.loads(sh('ip', '-j', 'addr') or '[]'):
        if i.get('ifname', '').startswith(('Vlan', 'Ethernet', 'PortChannel', 'eth0')):
            addrs += ['%s %s/%s' % (i['ifname'], a['local'], a['prefixlen'])
                      for a in i.get('addr_info', []) if a.get('scope') == 'global' and not a.get('dynamic')]
    s['addresses'] = sorted(addrs)
    s['default'] = sorted({'%s via %s' % (r.get('dev', ''), r.get('gateway', ''))
                           for r in json.loads(sh('ip', '-j', '-4', 'route', 'show', 'default') or '[]')})
    s['lanes'] = lane_counters(config)
    s['at'] = time.time()
    return s

class Report:
    def __init__(self):
        self.lines, self.fails = [], 0
    def ok(self, what):
        self.lines.append(('ok', what))
    def look(self, what):
        self.lines.append(('look', what))
    def fail(self, what):
        self.fails += 1
        self.lines.append(('FAIL', what))
    def show(self):
        for level in ('FAIL', 'look', 'ok'):
            for l, what in self.lines:
                if l == level:
                    print('%-5s %s' % (l, what))

def some(names, n=8):
    names = sorted(names, key=natural)
    return ', '.join(names[:n]) + (' and %d more' % (len(names) - n) if len(names) > n else '')

def same(r, what, old, new, good=None):
    """Everything in old is in new with the same value; what is new is only named."""
    gone = [k for k in old if k not in new]
    moved = [k for k in old if k in new and new[k] != old[k] and (good is None or new[k] != good)]
    if gone:
        r.fail('%s: missing: %s' % (what, some(gone)))
    if moved:
        r.fail('%s: changed: %s' % (what, some('%s (%s, was %s)' % (k, new[k] or 'none', old[k] or 'none') for k in moved)))
    extra = [k for k in new if k not in old]
    if extra:
        r.look('%s: new: %s' % (what, some(k + (' (%s)' % new[k] if new[k] else '') for k in extra)))
    if not gone and not moved:
        r.ok('%s: %d as before' % (what, len(old)))

def compare(old, new, log):
    r = Report()
    if not new['ready']:
        r.fail('orchagent has not finished the ports (no PortInitDone in APPL_DB)')

    up = lambda s: {n for n, c in s['containers'].items() if c['status'] == 'running'}
    down = up(old) - up(new)
    # a container of a feature this image has switched off is a configuration
    # change, listed below; any other that is gone is a fault
    off = {n for n in down if new['features'].get(n) in ('disabled', 'always_disabled')}
    if down - off:
        r.fail('containers not running: ' + some(down - off))
    if off:
        r.fail('containers not running because the feature is now disabled: ' + some(off))
    if up(new) - up(old):
        r.look('containers the old image did not run: ' + some(up(new) - up(old)))
    again = [n for n, c in new['containers'].items() if c['restarts'] or c['status'] == 'restarting']
    if again:
        r.fail('containers restarted by docker: ' + some(again))
    if not down and not again:
        r.ok('containers: %d running, none restarted' % len(up(new)))

    for name in ('orchagent', 'syncd'):
        if not new[name]:
            r.fail(name + ' is not running')
    if new['syncd']:
        args = ' '.join(a for _, a in new['syncd'].values())
        if ' -G' in args:
            r.look('syncd runs with -G: it asks the SAI for each port\'s counters at start. If syncd stops, or '
                   'counters are missing below, set DEVICE_METADATA|localhost enable_per_port_counter_discovery false')
        else:
            r.ok('syncd runs, without -G')

    ports = lambda s, f: {p: v[f] for p, v in s['ports'].items()}
    linked = lambda s: {p: 'up' for p, v in s['ports'].items() if v['oper_status'] == 'up'}
    lost = [p for p in linked(old) if p not in linked(new)]
    if lost:
        r.fail('ports without link that had it: ' + some(lost))
    else:
        r.ok('ports: the %d that had link have it' % len(linked(old)))
    if set(linked(new)) - set(linked(old)):
        r.look('ports with link that had none: ' + some(set(linked(new)) - set(linked(old))))
    for f in ('admin_status', 'speed', 'mtu', 'fec'):
        same(r, 'port ' + f.replace('_status', ' state'), ports(old, f), ports(new, f))

    same(r, 'port channels', old['lags'], new['lags'], good='up')
    same(r, 'port channel members', old['lag_members'], new['lag_members'], good='enabled')
    same(r, 'VLAN members', old['vlan_members'], new['vlan_members'], good='ok')
    same(r, 'VLAN tagging', old['vlan_modes'], new['vlan_modes'])
    same(r, 'ACL tables', old['acl_tables'], new['acl_tables'], good='Active')
    same(r, 'ACL rules', old['acl_rules'], new['acl_rules'], good='Active')
    same(r, 'mirror sessions', old['mirrors'], new['mirrors'], good='active')
    same(r, 'addresses', dict.fromkeys(old['addresses'], ''), dict.fromkeys(new['addresses'], ''))
    same(r, 'default route', dict.fromkeys(old['default'], ''), dict.fromkeys(new['default'], ''))
    same(r, 'services', old['units'], new['units'], good='active')

    if old['l2mc_vlans'] or new['l2mc_vlans']:
        same(r, 'snooping VLANs', dict.fromkeys(old['l2mc_vlans'], ''), dict.fromkeys(new['l2mc_vlans'], ''))
        static = {'%s:0.0.0.0:%s' % tuple(k.split('|')[:2]) for k in new['config'].get('L2MC_STATIC_MEMBER', {})
                  if k.count('|') == 2}
        miss = [g for g in old['l2mc_groups'] if g in static and g not in new['l2mc_groups']]
        if miss:
            r.fail('snooping: static groups not programmed: ' + some(miss))
        elif old['l2mc_chip'] and not new['l2mc_chip']:
            r.fail('snooping: no group in the chip (ASIC_DB), %d before' % old['l2mc_chip'])
        else:
            r.ok('snooping groups: %d in the chip (%d before; learned ones follow the hosts)' % (new['l2mc_chip'], old['l2mc_chip']))
    if 'traps' in old:
        same(r, 'CPU traps', old['traps'], new['traps'])
    if old['stp_ports'] and not new['stp_ports']:
        r.fail('spanning tree: no port state in the chip, %d before' % old['stp_ports'])

    # a lane that syncd polls no octets for, and a linked lane whose octets stand still
    if new['lanes']:
        none = [p for p, c in new['lanes'].items() if None in c]
        still = [p for p, c in new['lanes'].items() if None not in c and new['ports'].get(p, {}).get('oper_status') == 'up'
                 and c == new['lanes_first'].get(p)]
        if none:
            r.fail('split lanes with no octet counters: ' + some(none))
        if still:
            r.look('split lanes with link whose octets did not move in %d s: %s' % (SAMPLE, some(still)))
        if not none and not still:
            r.ok('split lanes: %d counted' % len(new['lanes']))
    if new['orchagent_first'] != {p: v[0] for p, v in new['orchagent'].items()}:
        r.fail('orchagent restarted during the check')

    # syslog, this boot
    def seen(pattern):
        return [l for l in log if re.search(pattern, l)]
    text = lambda l: re.sub(r'^\S+ \S+ +\S+ \S+ \S+ ', '', l)[:200]
    # supervisord's "exited:" is a program ending by itself, "stopped:" one it was told to end
    starts = seen(r'swss#supervisord.*(exited: orchagent |orchagent entered FATAL)|kernel.*orchagent.*segfault')
    if starts:
        r.fail('orchagent ended %d times this boot, last: %s' % (len(starts), text(starts[-1])))
    fdb = seen(r'swss#orchagent.*(Failed to create .*FDB|Failed to add FDB|addFdbEntry.*[Ff]ailed)')
    if fdb:
        r.fail('orchagent could not create %d FDB entries, last: %s' % (len(fdb), text(fdb[-1])))
    acl = seen(r'swss#orchagent.*(Failed to create ACL|Failed to add ACL rule|Failed to create .*ACL table)')
    if acl:
        r.fail('orchagent refused an ACL %d times, last: %s' % (len(acl), text(acl[-1])))
    skip = sorted({m.group(1) for m in (re.search(r'Skipping ACL table match field (\S+?):', l) for l in log) if m})
    if skip:
        used = {f for t in new['config'].get('ACL_TABLE_TYPE', {}).values()
                for f in (t.get('MATCHES@') or t.get('matches@') or '').split(',') if f}
        hit = [s for s in skip if s in used or s.replace('SAI_ACL_TABLE_ATTR_FIELD_', '') in used]
        (r.fail if hit else r.look)('orchagent left out ACL match fields the platform does not claim: ' + some(skip)
                                    + (' -- and a configured table type uses ' + some(hit) if hit else ''))
    bad = seen(r'syncd#syncd.*(Runtime error|shutdown-wait|shutdown request|Terminating|SAI discovery.*fail)')
    if bad:
        r.fail('syncd reported a failure: ' + text(bad[-1]))
    cores = [f for f in (os.listdir('/var/core') if os.path.isdir('/var/core') else [])
             if os.path.getmtime('/var/core/' + f) > time.time() - new['uptime']]
    if cores:
        r.fail('core files from this boot: ' + some(cores))
    kinds = error_kinds(log)
    new_kinds = {k: n for k, n in kinds.items() if k not in old['error_kinds']}
    if new_kinds:
        r.look('syslog: %d kinds of line at error level that the old image did not log:' % len(new_kinds))
        for k, n in sorted(new_kinds.items(), key=lambda e: -e[1])[:15]:
            r.look('    %d x %s' % (n, k))
        if any('Encountered failure' in k for k in new_kinds):
            r.look('    ("Encountered failure" repeats until orchagent restarts; the ERR line before its first is the cause)')
    else:
        r.ok('syslog: no kind of line at error level that the old image did not log')

    # CONFIG_DB: names only
    def flat(s):
        return {(t, k): f for t, ks in s['config'].items() for k, f in ks.items()}
    name = lambda tk: '%s|%s' % (tk[0], '<masked>' if tk[0] in SECRET_ROWS else tk[1])
    a, b = flat(old), flat(new)
    gone, more = [k for k in a if k not in b], [k for k in b if k not in a]
    changed = ['%s (%s)' % (name(k), ', '.join(sorted(f for f in set(a[k]) | set(b[k]) if a[k].get(f) != b[k].get(f))))
               for k in a if k in b and a[k] != b[k]]
    if gone:
        r.look('CONFIG_DB rows that are gone: ' + some(map(name, gone), 20))
    if more:
        r.look('CONFIG_DB rows that are new: ' + some(map(name, more), 20))
    if changed:
        r.look('CONFIG_DB rows with other fields: ' + some(changed, 20))
    if not gone and not more and not changed:
        r.ok('CONFIG_DB: %d rows, unchanged' % len(a))
    return r

def sampled():
    first = collect()
    time.sleep(SAMPLE)
    s = collect()
    s['orchagent_first'] = {p: v[0] for p, v in first['orchagent'].items()}
    s['lanes_first'] = first['lanes']
    return s

def summary(s):
    n = sum(p['oper_status'] == 'up' for p in s['ports'].values())
    print('%s, kernel %s, up %d min' % (s['version'], s['kernel'], s['uptime'] / 60))
    print('%d containers running, %d of %d ports with link, port channels %s, %d VLAN members, ACL tables %s, '
          '%d snooping VLANs' % (sum(c['status'] == 'running' for c in s['containers'].values()), n, len(s['ports']),
          ' '.join('%s=%s' % e for e in s['lags'].items()) or 'none', len(s['vlan_members']),
          ' '.join('%s=%s' % e for e in s['acl_tables'].items()) or 'none', len(s['l2mc_vlans'])))

if mode == 'show':
    summary(collect())
elif mode == 'before':
    s = collect()
    if not s['ready'] or not s['orchagent'] or not s['syncd']:
        print('this switch is not settled (no PortInitDone, orchagent or syncd): nothing recorded')
        sys.exit(2)
    s['error_kinds'] = error_kinds(syslog())
    os.makedirs(DIR, mode=0o700, exist_ok=True)
    os.chmod(DIR, 0o700)
    tmp = BEFORE + '.tmp'
    with os.fdopen(os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), 'w') as f:
        json.dump(s, f)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, BEFORE)
    summary(s)
    print('recorded in ' + BEFORE + '; on the new image: bash /host/post-upgrade-check.sh after')
else:
    try:
        with open(BEFORE) as f:
            old = json.load(f)
    except (OSError, ValueError) as e:
        print('no usable record of the old image (%s): run `before` there first' % e)
        sys.exit(2)
    end = time.time() + WAIT
    while True:
        s = sampled()
        r = compare(old, s, syslog())
        if not r.fails or time.time() >= end:
            break
        print('%d checks fail %d s after boot; reading again' % (r.fails, s['uptime']), flush=True)
        time.sleep(15)
    print('before: %s (recorded %s)' % (old['version'], time.strftime('%F %T', time.localtime(old['at']))))
    print('now:    %s, up %d s' % (s['version'], s['uptime']))
    if old['version'] == s['version']:
        r.look('this is the image the record was made on')
    r.show()
    left = sh('systemctl', 'list-timers', '--no-legend', 'sonic-upgrade-deadman.timer').split()
    if left:
        print('the dead-man timer is armed: ' + ' '.join(left[:6]))
    print('RESULT: ' + ('%d checks failed: do not confirm' % r.fails if r.fails else 'every check passed'))
    sys.exit(1 if r.fails else 0)
PY
