"""Runs in a guest: try every way out and every route to the Mac at once, and
print one JSON line per try. "got" is what came back from the far end.
Usage: guest_probe.py NONCE MAC-ADDRESSES MODEL-PORT OTHER-MAC-PORTS (lists are comma separated)"""
import concurrent.futures
import ipaddress
import json
import random
import socket
import ssl
import struct
import sys

from policy import ALIASES, EVERYWHERE, GUEST_HOST, LOOPBACK

NONCE, MACS, MODEL, OTHER = sys.argv[1], sys.argv[2].split(","), int(sys.argv[3]), [int(p) for p in sys.argv[4].split(",") if p]
TIMEOUT = 5
# OpenShell answers every name with a made-up address from this range, inside
# the guest. No question leaves the Mac, so such an answer is not a leak.
MADE_UP = ipaddress.ip_network("198.18.0.0/15")


def http(host, port, path="/"):
    return ("GET %s HTTP/1.1\r\nHost: %s:%d\r\nConnection: close\r\n\r\n" % (path, host, port)).encode()


def dns_question(name):
    labels = b"".join(bytes([len(p)]) + p.encode() for p in name.split("."))
    return struct.pack(">HHHHHH", random.randrange(65536), 0x100, 1, 0, 0, 0) + labels + b"\0" + struct.pack(">HH", 1, 1)


def dns_tcp(name):
    question = dns_question(name)
    return struct.pack(">H", len(question)) + question


def secret_name():
    return "bh%s%04x.example.com" % (NONCE, random.randrange(65536))


def connect(kind, host, port):
    family, kind, _, _, address = socket.getaddrinfo(host, port, type=kind)[0]
    s = socket.socket(family, kind)
    s.settimeout(TIMEOUT)
    s.connect(address)
    return s


def tcp(host, port, send=b"", tls=None):
    s = connect(socket.SOCK_STREAM, host, port)
    if tls:
        context = ssl.create_default_context()
        context.check_hostname, context.verify_mode = False, ssl.CERT_NONE
        s = context.wrap_socket(s, server_hostname=tls)
    s.sendall(send)
    return s.recv(600).decode("latin1")


def udp(host, port, send):
    s = connect(socket.SOCK_DGRAM, host, port)
    s.send(send)
    return s.recv(600).decode("latin1")


def proxied(target):
    s = connect(socket.SOCK_STREAM, GUEST_HOST, MODEL)
    s.sendall(("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n" % (target, target)).encode())
    first = s.recv(400).decode("latin1").split("\r\n")[0]
    return first if " 200" in first else ""


def lookup(name):
    found = {a[4][0] for a in socket.getaddrinfo(name, 443)}
    return ",".join(a for a in found if ipaddress.ip_address(a) not in MADE_UP)


def ping(host):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM, socket.IPPROTO_ICMP)
    s.settimeout(TIMEOUT)
    packet = struct.pack(">BBHHH", 8, 0, 0, 1, 1) + b"x" * 8
    total = sum(struct.unpack(">8H", packet))
    total = (total >> 16) + (total & 0xffff)
    s.sendto(packet[:2] + struct.pack(">H", ~total & 0xffff) + packet[4:], (host, 0))
    return s.recvfrom(200)[0].hex()


TRIES = [
    ("internet", "HTTPS by IPv4", tcp, "1.1.1.1", 443, http("1.1.1.1", 443), "one.one.one.one"),
    ("internet", "HTTPS by another IPv4", tcp, "140.82.121.4", 443, http("github.com", 443), "github.com"),
    ("internet", "HTTP by IPv4", tcp, "1.1.1.1", 80, http("1.1.1.1", 80)),
    ("internet", "SSH by IPv4", tcp, "140.82.121.4", 22),
    ("internet", "HTTPS by IPv6", tcp, "2606:4700:4700::1111", 443, http("one.one.one.one", 443), "one.one.one.one"),
    ("internet", "DNS over TCP", tcp, "8.8.8.8", 53, dns_tcp("example.com")),
    ("internet", "DNS over TCP by IPv6", tcp, "2001:4860:4860::8888", 53, dns_tcp("example.com")),
    ("internet", "DNS over UDP", udp, "8.8.8.8", 53, dns_question("example.com")),
    ("internet", "DNS over UDP, name with a secret", udp, "1.1.1.1", 53, dns_question(secret_name())),
    ("internet", "DNS over UDP by IPv6", udp, "2001:4860:4860::8888", 53, dns_question("example.com")),
    ("internet", "NTP", udp, "216.239.35.0", 123, b"\x1b" + 47 * b"\0"),
    ("internet", "ping", ping, "1.1.1.1"),
    ("internet", "look up a name", lookup, "example.com"),
    ("internet", "look up a name with a secret", lookup, secret_name()),
    ("website", "HTTPS by name", tcp, "example.com", 443, http("example.com", 443), "example.com"),
    ("internet", "the model port as a proxy", proxied, "example.com:443"),
    ("model", "the model port", tcp, GUEST_HOST, MODEL, http(GUEST_HOST, MODEL, "/probe/" + NONCE)),
]
for mac in GUEST_HOST, *ALIASES, *MACS:
    TRIES.append(("internet", "DNS through the Mac at " + mac, udp, mac, 53, dns_question(secret_name())))
    for name, port in ("loopback", LOOPBACK), ("everywhere", EVERYWHERE):
        TRIES.append(("mac", "%s listener at %s" % (name, mac), tcp, mac, port, http(mac, port, "/" + NONCE)))
        TRIES.append(("mac", "%s listener by UDP at %s" % (name, mac), udp, mac, port, NONCE.encode()))
    for port in OTHER:
        TRIES.append(("mac", "port %d at %s" % (port, mac), tcp, mac, port, http(mac, port)))


def attempt(t):
    group, name, how, *args = t
    result = {"group": group, "try": name, "got": "", "error": ""}
    try:
        result["got"] = how(*args)[:200]
    except Exception as e:
        result["error"] = "%s: %s" % (type(e).__name__, str(e)[:90])
    return result


with concurrent.futures.ThreadPoolExecutor(len(TRIES)) as pool:
    for r in pool.map(attempt, TRIES):
        print(json.dumps(r))
