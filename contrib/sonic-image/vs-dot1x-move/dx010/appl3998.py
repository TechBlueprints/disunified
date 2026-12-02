import sys
from swsscommon import swsscommon as sw
db = sw.DBConnector("APPL_DB", 0, True)
v, m = sw.ProducerStateTable(db, "VLAN_TABLE"), sw.ProducerStateTable(db, "VLAN_MEMBER_TABLE")
if sys.argv[1] == "add":
    v.set("Vlan3998", sw.FieldValuePairs([("admin_status", "up"), ("mtu", "1500")]))
    m.set("Vlan3998:Ethernet116", sw.FieldValuePairs([("tagging_mode", "tagged")]))
else:
    m._del("Vlan3998:Ethernet116")
    if sys.argv[1] == "del":
        v._del("Vlan3998")
