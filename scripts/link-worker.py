"""Short-lived authenticated UDP measurement worker. Python 2.7/3 on Linux."""
from __future__ import print_function
import binascii
import hashlib
import hmac
import json
import select
import socket
import struct
import sys
import time

clock = getattr(time, "monotonic", time.time)
me, hosts, port, secret, sources, interface = json.loads(sys.stdin.readline())
key = binascii.unhexlify(secret)
sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
if me == 0 and interface:
    if sys.platform == "darwin":
        sock.setsockopt(socket.IPPROTO_IP, 25, socket.if_nametoindex(interface))
    elif sys.platform.startswith("linux"):
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, interface.encode() + b"\0")
    else:
        raise ValueError("Unsupported interface binding")
sock.bind(("", port if me else 0))
print("ready")
ready = json.loads(sys.stdin.readline())
destinations = [i for i in ready if i and i != me and me in sources]


def packet(a, b, seq, reply):
    head = struct.pack("!BBBB", a, b, seq, reply)
    return head + hmac.new(key, head, hashlib.sha256).digest()


seen, sent, replies, arrivals = set(), {}, {}, {}
start = clock()
seq = 0
while clock() - start < 13:
    if seq < 24 and clock() - start >= .25 * seq + 2:
        for i in destinations:
            sent[(i, seq)] = clock()
            sock.sendto(packet(me, i, seq, 0), (hosts[i], port))
        seq += 1
    if not select.select([sock], [], [], .05)[0]:
        continue
    raw, addr = sock.recvfrom(64)
    if len(raw) != 36 or raw in seen:
        continue
    a, b, j, reply = struct.unpack("!BBBB", raw[:4])
    if b != me or a not in ready or j >= 24 or reply > 1:
        continue
    if not hmac.compare_digest(packet(a, b, j, reply), raw):
        continue
    seen.add(raw)
    if not reply and a in sources:
        arrivals[a] = arrivals.get(a, 0) + 1
        sock.sendto(packet(me, a, j, 1), addr)
    elif reply and (a, j) in sent:
        replies.setdefault(a, []).append(round((clock() - sent[a, j]) * 1000, 2))
print(json.dumps([arrivals, replies]))
