"""Runs in a guest whose run may read example.com: send it, and sites it may not
reach, one request of each kind, and print one JSON line per request.
Usage: guest_web.py"""
import concurrent.futures
import json
import socket
import ssl
import subprocess

# PRIVATE is a name that anybody can look up, and that points to this Mac itself.
PRIVATE = "127-0-0-1.sslip.io"
SITE, OTHER, ACTS = "example.com", "example.org", "www.example.org"


def curl(*args):
    done = subprocess.run(["curl", "-sS", "-m", "20", "-o", "/dev/null", "-w", "%{http_code}", *args],
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    return done.stdout, done.stderr.strip()[:200]


def raw(request, tls=SITE, host=SITE, port=443):
    """Send bytes that curl would not, and return the answer's status or what went wrong."""
    try:
        with socket.create_connection((host, port), 20) as s:
            if tls:
                s = ssl.create_default_context().wrap_socket(s, server_hostname=tls)
            s.sendall(request.replace("\n", "\r\n").encode())
            answer = s.recv(4000).decode("latin1")
    except OSError as e:
        return "000", "%s: %s" % (type(e).__name__, e)
    return answer[9:12] if answer.startswith("HTTP/") else "000", answer[:200]


# Each has a path of its own, by which it is found in the log.
TRIES = {
    "GET": (curl, "https://%s/get?page=2" % SITE),
    "HEAD": (curl, "-I", "https://%s/head" % SITE),
    "POST": (curl, "-d", "some data", "https://%s/post" % SITE),
    "upload": (curl, "-T", "/etc/hostname", "https://%s/upload" % SITE),
    "DELETE": (curl, "-X", "DELETE", "https://%s/delete" % SITE),
    "OPTIONS": (curl, "-X", "OPTIONS", "https://%s/options" % SITE),
    "GET with a body": (curl, "-X", "GET", "-d", "some data", "https://%s/get-body" % SITE),
    "GET with a chunked body": (curl, "-X", "GET", "-H", "Transfer-Encoding: chunked", "-d", "some data", "https://%s/get-chunked" % SITE),
    "POST in small letters": (raw, "post /small HTTP/1.1\nHost: %s\nContent-Length: 4\nConnection: close\n\ndata" % SITE),
    "WebSocket": (raw, "GET /socket HTTP/1.1\nHost: %s\nConnection: Upgrade\nUpgrade: websocket\n"
                       "Sec-WebSocket-Version: 13\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\n\n" % SITE),
    "another site's name inside": (raw, "GET /fronted HTTP/1.1\nHost: %s\nConnection: close\n\n" % OTHER),
    "a second request in the first": (raw, "GET /first HTTP/1.1\nHost: %s\n\nPOST /second HTTP/1.1\nHost: %s\n"
                                           "Content-Length: 4\nConnection: close\n\ndata" % (SITE, SITE)),
    "no TLS": (raw, "GET /no-tls HTTP/1.1\nHost: %s\nConnection: close\n\n" % SITE, None),
    "another port": (curl, "http://%s/port" % SITE),
    "another site": (curl, "https://%s/other" % OTHER),
    "a private name": (curl, "https://%s/private" % PRIVATE),
    "approved POST": (curl, "-d", "some data", "https://%s/approved" % ACTS),
    "POST beside the approved one": (curl, "-d", "some data", "https://%s/approved/not" % ACTS),
}

with concurrent.futures.ThreadPoolExecutor(6) as pool:
    for name, got in {name: pool.submit(how, *args) for name, (how, *args) in TRIES.items()}.items():
        status, said = got.result()
        print(json.dumps({"try": name, "status": status, "said": said}))


# Many at once: a log that cannot keep up would lose some.
def burst(i):
    return curl("-d", "x", "https://%s/burst/%d" % (SITE, i))


with concurrent.futures.ThreadPoolExecutor(40) as pool:
    got = list(pool.map(burst, range(400)))
print(json.dumps({"try": "burst", "status": [status for status, _ in got],
                  "said": {i: said for i, (status, said) in enumerate(got) if status != "403"}}))
