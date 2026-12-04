# leave-capture.py: what disunified-l2d's leave reads (docs/drivers/sonic.md
# 11.47), as collect.py's tagged sections, for scripts/sanitize-sonic.py and
# internal/drivers/sonic/testdata/l2d_leave.py: CONFIG_DB PORT, APPL_DB
# PORT_TABLE, COUNTERS_DB COUNTERS_PORT_NAME_MAP, ASIC_DB's port objects
# reduced to their admin state, STATE_DB's warm and fast restart rows, l2d's
# hold tables. Read-only; run on the switch: `python3 - < leave-capture.py`.
import json
import sys

from swsscommon.swsscommon import SonicV2Connector

DB = SonicV2Connector(use_unix_socket_path=True)
for n in ("CONFIG_DB", "APPL_DB", "COUNTERS_DB", "ASIC_DB", "STATE_DB"):
    DB.connect(n)


def dump(name, entries):
    sys.stdout.write("@@@ " + name + "\n")
    keys = sorted(entries)
    sys.stdout.write("{")
    for i, k in enumerate(keys):
        sys.stdout.write("\n" if i == 0 else ",\n")
        sys.stdout.write(json.dumps(k) + ": " + json.dumps(entries[k], sort_keys=True))
    sys.stdout.write("\n}\n" if keys else "}\n")


def table(db, *patterns, fields=None):
    out = {}
    for p in patterns:
        for k in DB.keys(db, p) or []:
            h = dict(DB.get_all(db, k) or {})
            out[k] = {f: h[f] for f in fields if f in h} if fields else h
    return out


dump("cfg_port", table("CONFIG_DB", "PORT|*"))
dump("appl_port", table("APPL_DB", "PORT_TABLE:*"))
dump("counters_map", table("COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"))
dump("asic_port", table("ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_PORT:*", fields=["SAI_PORT_ATTR_ADMIN_STATE"]))
dump("state_restart", table("STATE_DB", "WARM_RESTART_ENABLE_TABLE|*", "FAST_RESTART_ENABLE_TABLE|*"))
dump("l2_holds", table("STATE_DB", "DUI_LOOP_GUARD_TABLE|*", "DUI_BPDU_GUARD_TABLE|*"))
sys.stdout.write("@@@ end\n")
