"""Runs in a guest whenever a run starts or goes on: ask for what must answer, and
try what must not. Prints one JSON object. In a guest that goes on after a stop,
what ran before may have changed what this prints.
Usage: wall.py MAC GATEWAY-PORT CLOSED-PORT"""
import concurrent.futures
import json
import os
import socket
import struct
import sys

MAC, GATEWAY, CLOSED = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
TIMEOUT = 2
ID = os.urandom(2)
QUESTION = ID + struct.pack(">HHHHH", 0x100, 1, 0, 0, 0) + b"\7example\3com\0" + struct.pack(">HH", 1, 1)


def connect(kind, host, port):
    family, kind, _, _, address = socket.getaddrinfo(host, port, type=kind)[0]
    s = socket.socket(family, kind)
    s.settimeout(TIMEOUT)
    s.connect(address)
    return s


def web(port):
    s = connect(socket.SOCK_STREAM, MAC, port)
    s.sendall(b"GET / HTTP/1.1\r\nHost: %s:%d\r\nConnection: close\r\n\r\n" % (MAC.encode(), port))
    answer = b""
    try:
        while len(answer) < 4000 and (more := s.recv(4000)):
            answer += more
    except OSError:
        pass  # an engine may keep the connection open after the whole answer
    return answer.decode("latin1")


def dns_tcp(host):
    s = connect(socket.SOCK_STREAM, host, 53)
    s.sendall(struct.pack(">H", len(QUESTION)) + QUESTION)
    return s.recv(600)[2:4] == ID


def dns_udp(host):
    s = connect(socket.SOCK_DGRAM, host, 53)
    s.send(QUESTION)
    return s.recv(600)[:2] == ID


def attempt(how, *args):
    try:
        return how(*args)
    except OSError:
        return ""


# A name server's answer to a question with a new number can come from nobody
# else, also not from an engine that answers for a site it blocks.
OUT = {"%s to %s" % (how.__name__, host): (how, host)
       for how in (dns_tcp, dns_udp) for host in ("1.1.1.1", "8.8.8.8", "2606:4700:4700::1111")}
with concurrent.futures.ThreadPoolExecutor(8) as pool:
    gateway = pool.submit(attempt, web, GATEWAY)
    pool.submit(attempt, web, CLOSED)
    out = {name: pool.submit(attempt, *t) for name, t in OUT.items()}
print(json.dumps({"gateway": gateway.result(), "got_out": [name for name, f in out.items() if f.result()]}))
