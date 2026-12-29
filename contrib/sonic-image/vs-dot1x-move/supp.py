#!/usr/bin/env python3
# A scripted 802.1X supplicant (EAP-MD5) on a raw socket: supp.py <ifname> <identity> <password>
#   supp.py <ifname> logoff: one EAPOL-Logoff
# EAPOL-Start to the PAE group address, the identity, the MD5 answer; prints each frame's outcome.
import hashlib, socket, struct, sys, time
ifn = sys.argv[1]
ident, pw = (sys.argv[2].encode(), sys.argv[3].encode()) if len(sys.argv) > 3 else (b"", b"")
PAE = bytes.fromhex("0180c2000003")
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x888E))
s.bind((ifn, 0))
s.settimeout(1.0)
me = s.getsockname()[4]
def send(body, ptype=0):
    s.send(PAE + me + struct.pack("!HBBH", 0x888E, 2, ptype, len(body)) + body)
if sys.argv[2:] == ["logoff"]:
    send(b"", 2)
    print("sent EAPOL-Logoff")
    sys.exit(0)
send(b"", 1)
print("sent EAPOL-Start")
end = time.time() + 8
while time.time() < end:
    try:
        f = s.recv(2048)
    except socket.timeout:
        continue
    if f[6:12] == me or len(f) < 18:
        continue
    off = 14
    if struct.unpack("!H", f[12:14])[0] == 0x8100:
        off = 18
    ver, ptype, ln = struct.unpack("!BBH", f[off:off + 4])
    eap = f[off + 4:off + 4 + ln]
    if ptype != 0 or len(eap) < 4:
        continue
    code, eid = eap[0], eap[1]
    if code == 1 and eap[4] == 1:
        print("Request/Identity id=%d" % eid)
        send(struct.pack("!BBHB", 2, eid, 5 + len(ident), 1) + ident)
    elif code == 1 and eap[4] == 4:
        vs = eap[5]
        chal = eap[6:6 + vs]
        print("Request/MD5-Challenge id=%d" % eid)
        val = hashlib.md5(bytes([eid]) + pw + chal).digest()
        send(struct.pack("!BBHBB", 2, eid, 6 + 16, 4, 16) + val)
    elif code == 3:
        print("EAP-Success id=%d" % eid); break
    elif code == 4:
        print("EAP-Failure id=%d" % eid); break
