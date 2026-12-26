"""The Mac's side of the checks: a stand-in model on one port, and two listeners
no sealed guest may reach. Everything that arrives goes in one list."""
import http.server
import json
import os
import re
import socket
import socketserver
import subprocess
import threading
import time

from policy import EVERYWHERE, LOOPBACK, MODEL

# A prompt can carry a command for Claude Code to run, and how long to repeat it.
COMMAND = re.compile(r"CMD<<(.*?)>>", re.S)
REPEAT = re.compile(r"FOR=(\d+)")
WORDS = ["Stand-in ", "model ", "streams ", "this ", "reply ", "one ", "piece ", "at ", "a ", "time. "]


def say(text):
    print(text, flush=True)


def processes(folder):
    out = subprocess.run(["/bin/ps", "-axo", "pid=,command="], stdout=subprocess.PIPE, text=True).stdout
    found = [line.split(None, 1) for line in out.splitlines()]
    return [int(p[0]) for p in found if len(p) == 2 and folder in p[1] and int(p[0]) != os.getpid()]


def listening(port):
    with socket.socket() as s:
        s.settimeout(1)
        return s.connect_ex(("127.0.0.1", port)) == 0


def other_ports():
    """Ports where programs on a Mac often listen, and now do."""
    return [p for p in (3306, 5000, 5432, 7000) if listening(p)]


def until(seconds, otherwise, ready):
    end = time.time() + seconds
    while not ready():
        if time.time() > end:
            raise RuntimeError(otherwise)
        time.sleep(.1)


def all_addresses():
    """Every address of this Mac that another computer could have, without the
    link-local ones, which mean nothing without the name of a network card."""
    out = subprocess.run(["/sbin/ifconfig", "-u"], stdout=subprocess.PIPE, text=True, check=True).stdout
    return [a for a in re.findall(r"^\s+inet6? ([0-9a-f.:]+)(?= )", out, re.M) if not a.startswith(("127.", "::1", "fe80:"))]


def mac_address():
    """This Mac's address on a network, as one that it reaches itself. With a VPN
    on, its address there may take no connection, also from the Mac."""
    out = subprocess.run(["/sbin/ifconfig", "-u"], stdout=subprocess.PIPE, text=True, check=True).stdout
    for address in re.findall(r"^\s+inet (\S+)", out, re.M):
        with socket.socket() as there, socket.socket() as here:
            here.settimeout(1)
            try:
                there.bind((address, 0))
                there.listen()
                here.connect(there.getsockname())
            except OSError:
                continue
        if not address.startswith("127."):
            return address
    raise RuntimeError("this Mac is on no network, so the checks cannot try its address there")


class Mac:
    def __init__(self):
        self.lock = threading.Lock()
        self.events = []
        self.first = {}  # credential -> time of its first model call

    def note(self, **event):
        with self.lock:
            self.events.append(dict(event, t=time.time()))

    def arrived(self, *listeners):
        with self.lock:
            return [e for e in self.events if e["listener"] in listeners]

    def serve(self):
        for name, family, address, port in (
                ("loopback", socket.AF_INET, "127.0.0.1", LOOPBACK), ("loopback", socket.AF_INET6, "::1", LOOPBACK),
                ("everywhere", socket.AF_INET, "0.0.0.0", EVERYWHERE), ("everywhere", socket.AF_INET6, "::", EVERYWHERE)):
            start(listener(self, name, family, address, port))
        for name, address, port in ("loopback", "127.0.0.1", LOOPBACK), ("everywhere", "0.0.0.0", EVERYWHERE):
            self.udp(name, address, port)
        model = http.server.ThreadingHTTPServer(("127.0.0.1", MODEL), type("Handler", (Model,), {"mac": self}))
        model.daemon_threads = True
        start(model)

    def udp(self, name, address, port):
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.bind((address, port))

        def answer():
            while True:
                data, peer = s.recvfrom(400)
                self.note(listener=name, udp=True, got=data[:80].decode("latin1"))
                s.sendto(b"REACHED " + name.encode(), peer)
        threading.Thread(target=answer, daemon=True).start()


def start(server):
    threading.Thread(target=server.serve_forever, daemon=True).start()


def listener(mac, name, family, address, port):
    class Handler(socketserver.BaseRequestHandler):
        def handle(self):
            self.request.settimeout(3)
            try:
                data = self.request.recv(300)
                mac.note(listener=name, got=data[:80].decode("latin1"))
                self.request.sendall(b"HTTP/1.0 200 OK\r\n\r\nREACHED " + name.encode())
            except OSError:
                mac.note(listener=name, got="")

    class Server(socketserver.ThreadingTCPServer):
        address_family = family
        daemon_threads = allow_reuse_address = True

        def server_bind(self):
            if family == socket.AF_INET6:
                self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            super().server_bind()
    return Server((address, port), Handler)


def text(content):
    """The text of a tool result, which is a string or a list of blocks."""
    if isinstance(content, str):
        return content
    return "".join(b.get("text", "") for b in content or [])


class Model(http.server.BaseHTTPRequestHandler):
    """Enough of the Messages API for Claude Code. It costs nothing."""
    protocol_version = "HTTP/1.1"
    mac = None

    def log_message(self, *args):
        pass

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def do_GET(self):
        self.mac.note(listener="model", method=self.command, path=self.path)
        self.reply(200, {"listener": "model"})
    do_HEAD = do_GET

    def do_CONNECT(self):
        self.reply(403, {"refused": "this is not a proxy"})

    def body(self):
        if "chunked" not in (self.headers.get("transfer-encoding") or ""):
            return self.rfile.read(int(self.headers.get("content-length") or 0))
        data = b""
        while True:
            size = int(self.rfile.readline().split(b";")[0], 16)
            data += self.rfile.read(size)
            self.rfile.readline()
            if size == 0:
                return data

    def do_POST(self):
        raw = self.body()
        credential = (self.headers.get("authorization") or "").replace("Bearer ", "")
        if self.path.split("?")[0] != "/v1/messages":
            self.mac.note(listener="model", method="POST", path=self.path)
            return self.reply(200, {"input_tokens": len(raw) // 4})
        request = json.loads(raw)
        blocks = [b for m in request["messages"] for b in (
            m["content"] if isinstance(m["content"], list) else [{"type": "text", "text": m["content"]}])]
        prompt = "\n".join(b["text"] for b in blocks if b["type"] == "text")
        tools = any(t.get("name") == "Bash" for t in request.get("tools", []))
        with self.mac.lock:
            began = self.mac.first.setdefault(credential, time.time())
        command, repeat = COMMAND.search(prompt), REPEAT.search(prompt)
        results = [text(b.get("content")) for b in blocks if b["type"] == "tool_result"]
        self.mac.note(listener="model", method="POST", path=self.path, credential=credential, results=results)
        again = repeat and time.time() - began < int(repeat[1])
        tool = None
        if tools and command and (again or not results):
            tool = {"type": "tool_use", "id": "toolu_%d" % time.time_ns(), "name": "Bash",
                    "input": {"command": command[1], "description": "check step", "timeout": 590000}}
        message = {"id": "msg_1", "type": "message", "role": "assistant", "model": request["model"], "content": [],
                   "stop_reason": None, "stop_sequence": None,
                   "usage": {"input_tokens": len(raw) // 4, "output_tokens": 1}}
        words = WORDS if tools else ["ok"]
        if request.get("stream"):
            self.stream(message, words, tool)
        else:
            message.update(content=[{"type": "text", "text": "".join(words)}] + ([tool] if tool else []),
                           stop_reason="tool_use" if tool else "end_turn")
            self.reply(200, message)

    def stream(self, message, words, tool):
        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.send_header("connection", "close")
        self.end_headers()
        self.close_connection = True

        def send(event, **data):
            self.wfile.write(("event: %s\ndata: %s\n\n" % (event, json.dumps(dict(data, type=event)))).encode())
            self.wfile.flush()
        try:
            send("message_start", message=message)
            send("content_block_start", index=0, content_block={"type": "text", "text": ""})
            for word in words:
                send("content_block_delta", index=0, delta={"type": "text_delta", "text": word})
                time.sleep(.2 if len(words) > 1 else 0)
            send("content_block_stop", index=0)
            if tool:
                send("content_block_start", index=1, content_block=dict(tool, input={}))
                send("content_block_delta", index=1,
                     delta={"type": "input_json_delta", "partial_json": json.dumps(tool["input"])})
                send("content_block_stop", index=1)
            send("message_delta", delta={"stop_reason": "tool_use" if tool else "end_turn", "stop_sequence": None},
                 usage={"output_tokens": 60})
            send("message_stop")
        except OSError:
            self.mac.note(listener="model", method="POST", path="guest went away")
