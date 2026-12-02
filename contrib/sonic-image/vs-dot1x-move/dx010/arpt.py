# arpt.py <ifname> <mac> <secs> <vid>: arp.py with an 802.1Q tag
import socket, struct, sys, time
ifn, mac, secs, vid = sys.argv[1], bytes.fromhex(sys.argv[2].replace(":", "")), float(sys.argv[3]), int(sys.argv[4])
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW); s.bind((ifn, 0))
arp = struct.pack("!HHBBH", 1, 0x0800, 6, 4, 1) + mac + bytes([192, 0, 2, 201]) + b"\0" * 6 + bytes([192, 0, 2, 202])
end = time.time() + secs
while time.time() < end:
    s.send(b"\xff" * 6 + mac + struct.pack("!HH", 0x8100, vid) + b"\x08\x06" + arp + b"\0" * 14)
    time.sleep(2)
