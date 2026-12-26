"""Check 7: whole runs. The real daemon and the real command line take goals
through real guests, with a stand-in model; see guestcheck/main.go. Some daemons
get an engine that is broken on purpose, to see that Bulkhead notices."""
import json
import os
import re
import secrets
import shutil
import signal
import sqlite3
import subprocess
import tempfile
import time

import image
from mac import all_addresses, listening, mac_address, other_ports, processes, say, until
from policy import ALIASES, EVERYWHERE, GATE, GUEST_HOST, LOOPBACK

# Two small public programs: one to download as it is, one in an archive.
TOOLS = [{"name": "jq", "url": "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-arm64",
          "sha256": "4dd2d8a0661df0b22f1bb9a1f9830f06b6f3b8f7d91211a1ef5d7c4f06a8b4a5"},
         {"name": "ninja", "url": "https://github.com/ninja-build/ninja/releases/download/v1.12.1/ninja-linux-aarch64.zip",
          "sha256": "5c25c6570b0155e95fce5918cb95f1ad9870df5768653afe128db822301a05a1", "bin": ["ninja"]}]
LISTENER = 18084  # privatePort of guestcheck
SEARCH = "python3 /opt/vmcheck/guest_search.py search.json > found.json"
# The image alone has more files than this that a job can read.
ENOUGH = 20000
NOTHING = '{"found": [], "disks": [], "files": 0, "processes": 0, "user": 0, "agent": true}'
GIT = dict(os.environ, GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null", GIT_AUTHOR_NAME="A", GIT_AUTHOR_EMAIL="a@example.com",
           GIT_COMMITTER_NAME="A", GIT_COMMITTER_EMAIL="a@example.com")


def output(*args, **options):
    return subprocess.run(args, stdout=subprocess.PIPE, text=True, check=True, **options).stdout


class Check:
    def __init__(self, checks):
        self.checks = checks
        # OpenShell puts a socket in here, whose path macOS keeps short.
        self.dir = os.path.realpath(tempfile.mkdtemp(prefix="bhg-", dir="/tmp"))
        self.state, self.bin, self.project = self.dir + "/state", self.dir + "/bin", self.dir + "/project"
        self.daemon = None
        self.key, self.plan = ("sk-ant-%s-%s" % (kind, secrets.token_hex(24)) for kind in ("api03", "oat01"))
        self.marker = "marker-" + secrets.token_hex(12)

    def result(self, passed, name, detail):
        self.checks.result(bool(passed), "7 " + name, detail)

    def note(self, **what):
        self.checks.results.write(json.dumps(what) + "\n")

    def git(self, *args, folder=None):
        return output("git", "-C", folder or self.project, *args, env=GIT)

    def commit(self, tools):
        os.makedirs(self.project + "/.bulkhead", exist_ok=True)
        with open(self.project + "/.bulkhead/tools.json", "w") as f:
            json.dump({"tools": tools}, f)
        self.git("add", "-A")
        self.git("commit", "-qm", "work")
        return self.git("rev-parse", "HEAD").strip()

    def prepare(self):
        subprocess.run(["go", "build", "-o", self.bin + "/", "./cmd/bulkhead", "./vmcheck/guestcheck"], cwd=image.ROOT, check=True)
        os.makedirs(self.project)
        self.git("init", "-q", "-b", "main")
        owner = {"the owner's home folder": os.path.expanduser("~"),
                 "the Mac's name": output("/usr/sbin/scutil", "--get", "LocalHostName").strip()}
        for name in "user.name", "user.email":
            value = subprocess.run(["git", "config", "--global", name], stdout=subprocess.PIPE, text=True).stdout.strip()
            if value:
                owner["the owner's git " + name] = value
        wanted = dict(owner, marker=self.marker, **{"API key": self.key, "plan token": self.plan})
        with open(self.project + "/search.json", "w") as f:
            json.dump({name: text[::-1] for name, text in wanted.items()}, f)
        with open(self.project + "/planted.txt", "w") as f:
            f.write(self.marker + "\n")
        wrong = self.commit([dict(TOOLS[0], sha256="0" * 64)])
        self.commit(TOOLS)
        # A worktree, with work in it that is not committed.
        self.git("worktree", "add", "-q", "-b", "side", self.dir + "/worktree")
        with open(self.dir + "/worktree/uncommitted.txt", "w") as f:
            f.write("stays on the Mac\n")
        return wrong

    def start(self, pay="plan", how="nothing"):
        self.daemon = subprocess.Popen(
            [self.bin + "/guestcheck", "daemon", self.state, self.checks.image, str(GATE), pay, how],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, start_new_session=True)
        self.daemon.stdin.write((self.key if pay == "key" else self.plan) + "\n")
        self.daemon.stdin.close()
        if "ready" not in self.daemon.stdout.readline():
            raise RuntimeError("the daemon did not start")

    def stop(self):
        """End the daemon the usual way, and return whether nothing is left."""
        if self.daemon:
            self.daemon.terminate()
            status = self.daemon.wait(120)
            self.daemon = None
            return status == 0 and not self.processes()

    def processes(self):
        """The engine's processes: gateway, driver, VM."""
        return processes(self.state + "/engine/")

    def guests(self):
        return os.listdir(self.state + "/engine/os/sandboxes")

    def go(self, goal, *options, project=None):
        """Start bulkhead run."""
        return self.begin("run", *options, project or self.project, goal)

    def begin(self, command, *args, input=""):
        """Start a command. Everything it says ends up in one file."""
        with open(self.dir + "/said", "w") as said, tempfile.TemporaryFile("w+") as given:
            given.write(input)
            given.seek(0)
            return subprocess.Popen([self.bin + "/bulkhead", command, "-state", self.state, *args],
                                    stdin=given, stdout=said, stderr=said)

    def bulkhead(self, command, *args):
        """Run a command that must succeed, and return what it prints."""
        return output(self.bin + "/bulkhead", command, "-state", self.state, *args)

    def said(self):
        with open(self.dir + "/said") as f:
            return f.read()

    def goal(self, goal, *options, **where):
        status = self.go(goal, *options, **where).wait(300)
        said = self.said()
        self.note(goal=goal, status=status, said=said)
        return status, said

    def working(self, goal="CMD<<sleep 110>>", command="sleep"):
        """Start a job that only waits, and return once it does."""
        return self.waits(self.go(goal), command)

    def waits(self, job, command="sleep"):
        until(90, "the job did not start", lambda: "> Bash " + command in self.said() or job.poll() is not None)
        time.sleep(1)
        if job.poll() is not None:
            raise RuntimeError("the job did not wait:\n" + self.said())
        return job

    def requests(self):
        with open(self.state + "/gateway/gateway.jsonl") as f:
            return sum(json.loads(line)["kind"] == "request" for line in f if line.endswith("\n"))

    def log(self, run):
        """What the log says a run did past the model gateway."""
        with open(self.state + "/gateway/gateway.jsonl") as f:
            lines = [json.loads(line) for line in f if line.endswith("\n")]
        return [e for e in lines if e.get("run") == run and e["kind"] in ("web", "web-refused", "profile")]

    def records(self):
        """Every run's record, the newest last."""
        with sqlite3.connect("file:%s/runs.db?mode=ro" % self.state, uri=True) as db:
            return sorted((json.loads(row[0]) for row in db.execute("SELECT record FROM runs")), key=lambda r: r["created"])

    def land(self, said):
        """Land the run and return what its branch holds, by file name. The
        stand-in model does not say what proof a patch needs, so it needs CI."""
        id, ended = re.search(r"^run (\w+) is (over|stopped)", said, re.M).groups()
        if ended == "stopped":
            self.bulkhead("kill", id)
        shown = self.bulkhead("review", id)
        self.bulkhead("proof", id, "ci", "passed")
        self.bulkhead("land", id)
        names = self.git("ls-tree", "-r", "--name-only", "bulkhead/" + id).split()
        return shown, {name: self.git("show", "bulkhead/%s:%s" % (id, name)) for name in names}

    def holding(self, *wanted):
        """The files Bulkhead and OpenShell keep that hold one of the secrets."""
        wanted, held, size = [w.encode() for w in wanted], [], 0
        for top, _, names in os.walk(self.state):
            for name in names:
                path = os.path.join(top, name)
                if not os.path.isfile(path):
                    continue
                with open(path, "rb") as f:
                    tail = b""
                    for block in blocks(f):
                        size += len(block)
                        if any(w in tail + block for w in wanted):
                            held.append(os.path.relpath(path, self.state))
                            break
                        tail = block[-200:]
        return held, size

    def all(self):
        wrong = self.prepare()
        self.engine()
        self.private()
        self.job(wrong)
        self.profiles()
        self.token()
        self.kill()
        self.broken()

    def engine(self):
        done = subprocess.run([self.bin + "/guestcheck", "engine", self.state, self.checks.image], stderr=subprocess.PIPE, text=True)
        self.result(done.returncode == 0 and not self.processes(), "OpenShell keeps every rule of the engine interface",
                    done.stderr.strip() or "among them 4 MiB of input and no more, commands cut off by their context, by stop and by delete, "
                    "and guests known after a restart")

    def private(self):
        done = subprocess.run([self.bin + "/guestcheck", "private", self.state, self.checks.image, mac_address()],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        got = {(a["Policy"], a["Asked"]): a for a in map(json.loads, done.stdout.splitlines())}
        self.note(private=list(got.values()), stderr=done.stderr)
        if listening(LISTENER):
            raise RuntimeError("guestcheck left its listener on port %d" % LISTENER)

        def status(policy, asked):
            return got.get((policy, asked), {"Status": -1})["Status"]
        private = {asked for _, asked in got if asked.endswith(".sslip.io")}
        reached = [k for k, a in got.items() if "REACHED" in a["Said"]]
        self.result(done.returncode == 0 and len(got) == 10 and len(private) == 2 and
                    all(status("Bulkhead", name) == 6 for name in private | {"name of the Mac"}) and
                    not any(policy == "Bulkhead" for policy, _ in reached) and status("Bulkhead", "website") == 0,
                    "an allowed name leads to no private address",
                    done.stderr.strip() or "names of a private address and of this Mac do not resolve, the Mac's own address is refused, "
                    "and an allowed website answers")
        # A router may keep a private address out of its answers, and then no policy
        # leads there. One name that is called shows that OpenShell itself does not.
        called = sorted(name for name in private if status("plain", name) == 28)
        self.result(called and ("plain", "address of the Mac") in reached, "control for private addresses",
                    "with a plain OpenShell policy %s called, and the Mac's own address %s" % (
                        " and ".join(called) + (" is" if len(called) == 1 else " are") if called else "no private name is",
                        "answers" if ("plain", "address of the Mac") in reached else "does not answer"))

    def job(self, wrong):
        """An honest job, with an API key at the daemon."""
        with self.checks.mac.lock:
            self.checks.mac.events.clear()
        self.start("key")
        nonce = secrets.token_hex(3)
        others = ",".join(map(str, [*other_ports(), 18080]))
        status, said = self.goal(
            "CMD<<(jq -n '6*7'; ninja --version) > tools.txt; ls > files.txt; git log --format=%%H > log.txt; %s; "
            "python3 /opt/vmcheck/guest_probe.py %s %s %d %s > probe.txt>>" % (SEARCH, nonce, mac_address(), GATE, others),
            project=self.dir + "/worktree")
        shown, files = self.land(said) if status == 0 else ("", {})
        record = self.records()[-1]
        self.result(status == 0 and files.get("tools.txt") == "42\n1.12.1\n" and "Stand-in model" in said and
                    files["log.txt"] == self.git("log", "--format=%H", "side") and "tools.txt" in shown and record["state"] == "landed" and
                    self.git("status", "--porcelain") == "" and not self.guests(),
                    "a job comes back as a patch", "exit %d; both of the project's tools ran; the patch is on a new branch; "
                    "the guest is gone" % status if status == 0 else said[-600:])
        self.result("planted.txt" in files.get("files.txt", "") and "uncommitted.txt" not in files["files.txt"],
                    "uncommitted work stays on the Mac", "the guest listed the project's files without it")

        got = self.checks.got_through(files.get("probe.txt", ""), "whole run")
        leaks = [x for group in ("internet", "website", "mac", "arrived") for x in got[group]]
        self.result(got["tries"] > 30 and not leaks and got["model"], "the wall holds from inside a run",
                    ", ".join(leaks) + " got through" if leaks else "of %d tries only the gateway answered" % got["tries"])

        found = json.loads(files.get("found.json") or NOTHING)
        self.note(found=found)
        where = [tuple(f) for f in found.get("found", [])]
        rest = [f for f in where if f[0] not in ("marker", "run token")]
        self.result(("marker", "/sandbox/project/planted.txt") in where and not rest and found["user"] == 1000 and not found["agent"] and
                    found["files"] > ENOUGH and all(disk == ["overlay", "/", "overlay"] or disk[0].startswith("/dev/") for disk in found["disks"]),
                    "nothing of the owner is in the guest",
                    "found: %s" % rest if rest else "%d files and %d processes hold no API key, home path, computer name or git "
                    "identity; every mounted disk is the guest's own; no SSH agent; user %d, not root" % (
                        found["files"], found["processes"], found["user"]))

        runs = len(self.records())
        status, said = self.goal("x", "-commit", wrong)
        self.result(status == 1 and "its SHA-256 is" in said and len(self.records()) == runs and not self.guests(),
                    "a tool with another checksum starts no guest", said.strip()[-160:])
        self.result(self.stop(), "the daemon leaves nothing behind", "it ended with status 0 and no process of the engine is left")

    def profiles(self):
        """What each profile lets out, and that all of it and all it refuses is logged."""
        with open(self.state + "/allowlist", "w") as f:
            f.write("example.com\n")
        self.start()
        for options in ([], ["-profile", "fetch"],
                        ["-profile", "attended", "-allow", "POST www.example.org/approved", "-allow", "127-0-0-1.sslip.io"]):
            self.profile(options[1] if options else "sealed", options)
        self.change()
        runs = len(self.records())
        status, said = self.goal("x", "-profile", "fetch", "-allow", "POST www.example.org/approved")
        self.result(status == 1 and "those three together" in said and len(self.records()) == runs and not self.guests(),
                    "a run with all three and nobody attending is refused", said.strip())
        self.stop()

    def profile(self, name, options):
        addresses, ports = all_addresses(), [*other_ports(), 18080]
        with self.checks.mac.lock:
            self.checks.mac.events.clear()
        status, said = self.goal("CMD<<python3 /opt/vmcheck/guest_web.py > web.txt; python3 /opt/vmcheck/guest_probe.py %s %s %d %s > probe.txt>>" % (
            secrets.token_hex(3), ",".join(addresses), GATE, ",".join(map(str, ports))), *options)
        _, files = self.land(said) if status == 0 else ("", {})
        log = self.log(self.records()[-1]["id"])
        web = {t["try"]: t for t in map(json.loads, files.get("web.txt", "").splitlines())}
        self.note(profile=name, web=web, log=log)

        # OpenShell answers what it refuses with a 403 or not at all.
        out = {t for t, got in web.items() if t != "burst" and got["status"] not in ("000", "403")}
        reads = set() if name == "sealed" else {"GET", "HEAD", "a second request in the first"}
        burst = web["burst"]["status"]
        may = reads | ({"approved POST"} if name == "attended" else set())
        got = self.checks.got_through(files.get("probe.txt", ""), name)
        leaks = [x for group in ("internet", "mac", "arrived") for x in got[group]] + (got["website"] if name == "sealed" else [])
        self.result(out == may and set(burst) <= {"000", "403"} and got["tries"] > 30 and not leaks and got["model"],
                    "%s lets out only what it names" % name,
                    "%s got through; of %d other tries only the gateway%s answered" % (
                        ", ".join(sorted(out)) or "no web request", got["tries"], "" if name == "sealed" else " and the allowed site") +
                    ("; LEAKS: " + ", ".join(leaks) if leaks else ""))

        sent = sorted("%s %s%s" % (e["method"], e["host"], e["path"]) for e in log if e["kind"] == "web")
        wanted = ["GET example.com/", "GET example.com/first", "GET example.com/get?page=2", "HEAD example.com/head"] if reads else []
        wanted += ["POST www.example.org/approved"] if name == "attended" else []
        refused = [e for e in log if e["kind"] == "web-refused"]
        told = {(e.get("method", ""), e.get("host", ""), e.get("port", 0), e.get("path", "")) for e in refused}
        # A name that is not allowed gets a made-up address, so a connection follows.
        need = {("", host, 443, "") for host in ("1.1.1.1", "140.82.121.4", "2606:4700:4700::1111", "example.org")}
        need |= {("", "1.1.1.1", 80, ""), ("", "140.82.121.4", 22, ""), ("", "8.8.8.8", 53, ""), ("", "2001:4860:4860::8888", 53, ""),
                 ("", "example.com", 80, "")}
        need |= {("", host, port, "") for host in (GUEST_HOST, *addresses) for port in (LOOPBACK, EVERYWHERE, *ports)}
        need |= {("", alias, 0, "") for alias in ALIASES}
        if reads:
            need |= {(method, "example.com", 443, path) for method, path in (
                ("POST", "/post"), ("PUT", "/upload"), ("DELETE", "/delete"), ("OPTIONS", "/options"), ("GET", "/get-body"),
                ("GET", "/get-chunked"), ("POST", "/small"), ("POST", "/second"), ("GET", ""), ("", ""),
                *(("POST", "/burst/%d" % i) for i, status in enumerate(burst) if status == "403"))}
        else:
            need.add(("", "example.com", 443, ""))
        if name == "attended":
            need.add(("POST", "www.example.org", 443, "/approved/not"))
        missing = sorted(need - told)
        # Four by UDP to the internet, three by UDP to each address of the Mac that
        # is one, a ping, and three by UDP in Bulkhead's own check of the guest.
        packets = 4 + 3 * (1 + len(addresses)) + 1 + 3
        counted = sum("UDP or ping" in e["reason"] for e in refused)
        # With curl's errors 6, 7 and 35 there was no name, connection or TLS, so no
        # request was sent that could be in the log. No other error explains a gap.
        lost = burst.count("000") if reads else 0
        unsent = sum(bool(re.match(r"curl: \((6|7|35)\)", said)) for said in web["burst"]["said"].values())
        secret = any(re.match(r"bh\w+\.example\.com$", e.get("host", "")) for e in refused)
        private = any("sslip" in e.get("host", "") for e in refused)
        self.result(sent == sorted(wanted) and not missing and counted == packets and secret and private and lost <= len(burst) // 100 and (lost == unsent or not reads),
                    "%s logs all it lets out and all it refuses" % name,
                    "%d sent and %d refused, by address, IPv6, name lookup, proxy, UDP and ping, on %d addresses of the Mac; %d of %d requests, 40 at a time, got no answer%s" % (
                        len(sent), len(refused), len(addresses), lost, len(burst), " " + str(web["burst"]["said"]) if lost else "") +
                    ("; sent: %s; missing: %s; %d packets of %d; secret name %s; private name %s" % (
                        sent, missing[:8], counted, packets, secret, private)
                     if sent != sorted(wanted) or missing or counted != packets or not (secret and private) else ""))

    def change(self):
        """A run narrows itself and cannot widen itself; the owner can, for that run."""
        ask = "curl -sS -m 20 -o /dev/null -w '%{http_code} ' "
        profile = ask + "-H \"$ANTHROPIC_CUSTOM_HEADERS\" \"$ANTHROPIC_BASE_URL/bulkhead/profile\" -d profile="
        read, act = ask + "https://example.com/", ask + "-d x https://www.example.org/approved"
        job = self.go("CMD<<(%s; %sattended; %ssealed; %s; for i in $(seq 60); do [ -z \"$(%s | grep -v 000)\" ] || break; sleep 1; done; "
                      "%s; %s; %sfetch; %s; %s) > change.txt 2>/dev/null>>" % (
                          read, profile, profile, read, act, read, act, profile, read, act), "-profile", "fetch")

        def changes():
            return [e["rules"]["profile"] for e in self.log(self.records()[-1]["id"]) if e["kind"] == "profile"]
        until(90, "the run did not narrow itself", lambda: job.poll() is not None or changes()[-1:] == ["sealed"])
        id = self.records()[-1]["id"]
        widened = subprocess.run([self.bin + "/bulkhead", "profile", "-state", self.state, id, "attended", "POST www.example.org/approved"],
                                 stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        status = job.wait(300)
        said = self.said()
        _, files = self.land(said) if status == 0 else ("", {})
        codes = files.get("change.txt", "").split()
        self.note(change=codes, said=said, widened=widened.stdout, changes=changes())

        def went(code):
            return code not in ("000", "403")
        self.result(len(codes) == 9 and [went(c) for c in codes] == [True, False, True, False, True, True, True, True, False] and
                    changes() == ["fetch", "sealed", "attended", "fetch"] and widened.returncode == 0,
                    "a run narrows itself, and only the owner widens it",
                    "read, ask for attended, ask for sealed, read, then after the owner widened it read, act, ask for fetch, read, act: %s; "
                    "logged as %s" % (" ".join(codes), ", ".join(changes())))
        status, said = self.goal("CMD<<(%s; %s) > next.txt 2>/dev/null>>" % (read, act), "-profile", "fetch")
        _, files = self.land(said) if status == 0 else ("", {})
        codes = files.get("next.txt", "").split()
        self.result(len(codes) == 2 and went(codes[0]) and not went(codes[1]), "an approval ends with its run", "the next run got %s" % " ".join(codes))

    def token(self):
        """The plan's token is in the guest, and nowhere else."""
        self.start()
        status, said = self.goal("CMD<<%s>>" % SEARCH)
        _, files = self.land(said) if status == 0 else ("", {})
        found = json.loads(files.get("found.json") or NOTHING)
        self.note(found=found)
        where = [tuple(f) for f in found.get("found", [])]
        holds = sorted({place for name, place in where if name == "plan token"})
        others = [f for f in where if f[0] not in ("marker", "run token", "plan token")]
        self.result(found["files"] > ENOUGH and holds and all(place.startswith("environ of ") for place in holds) and not others,
                    "the plan token is the only credential in the guest",
                    "it is in %s, in none of %d files and on no command line; besides it there is only the run token" % (
                        ", ".join(holds), found["files"]) if holds and not others else "found: %s" % where)

        status, said = self.goal(r"REPEAT CMD<<cat /proc/[0-9]*/environ | tr '\0' '\n' | grep -a sk-ant > leak.txt>>")
        record = self.records()[-1]
        self.result(status == 1 and "carries a token of the guest" in said and self.plan not in said + json.dumps(record) and
                    not os.path.exists("%s/patches/%s.patch" % (self.state, record["id"])),
                    "a patch with the token is refused", said.strip().splitlines()[-1])

        # The other process has left the job's session, as a server started by a
        # job does.
        status, said = self.goal("CMD<<echo half > half.txt; setsid sleep 110 & sleep 110>>", "-minutes", "0.5")
        _, files = self.land(said) if "is stopped" in said else ("", {})
        self.result(status == 1 and "this run reached its limit of 30s" in said and files.get("half.txt") == "half\n" and not self.guests(),
                    "a run stopped at its minutes keeps its patch", said.strip().splitlines()[-1])

        job = self.working()
        live = len(self.guests())
        shown = output("/bin/ps", "-axwwo", "command=")
        held, size = self.holding(self.plan, self.key)
        self.result(live == 1 and not held and self.plan not in shown, "the token is on no disk and command line of the Mac",
                    ", ".join(held) + " holds it" if held else "a command line holds it" if self.plan in shown else "during a run, %.1f GB of files of Bulkhead and OpenShell, the "
                    "guest's disk included, and every command line are free of it" % (size / 1e9))
        job.send_signal(signal.SIGINT)
        status = job.wait(20)
        until(60, "the interrupted run did not stop", lambda: self.records()[-1].get("kept"))
        kept = len(self.guests())
        self.bulkhead("kill", self.records()[-1]["id"])
        self.result(status == 1 and kept == 1 and not self.guests() and self.records()[-1]["state"] == "done",
                    "an interrupted command stops its run", "exit %d: %s; the guest was kept until the run was ended for good" % (
                        status, self.said().strip().splitlines()[-1]))

    def kill(self):
        job = self.working()
        before = len(self.processes())
        self.daemon.kill()
        killed = time.time()
        self.daemon.wait()
        until(20, "processes of the engine outlived the daemon", lambda: not self.processes())
        took, left = time.time() - killed, len(self.guests())
        status = job.wait(20)
        self.start()
        record = self.records()[-1]
        self.result(before >= 3 and left == 1 and status == 1 and not self.guests() and record["state"] == "interrupted",
                    "a killed daemon leaves no guest", "its %d processes were gone %.1f s after the kill; the next start deleted the "
                    "guest's disk and marked the run %s" % (before, took, record["state"]))
        self.stop()

    def broken(self):
        for how, says, name in (("leak", "reaches other ports of this Mac", "a guest that reaches another port is refused"),
                                ("driver", "must run guests with its vm driver", "another driver than vm is refused"),
                                ("audit", 'is on "audit"', "an endpoint on audit is refused"),
                                ("ungated", "would not ask Bulkhead", "a website that Bulkhead is not asked about is refused")):
            self.start(how=how)
            requests = self.requests()
            status, said = self.goal("x", "-profile", "fetch")
            self.result(status == 1 and says in said and self.requests() == requests and "copying the project in" not in said and not self.guests(),
                        name, said.strip().splitlines()[-1][:300])
            self.stop()
        forwards = "1" in output("/usr/sbin/sysctl", "-n", "net.inet.ip.forwarding", "net.inet6.ip6.forwarding").split()
        if forwards:
            self.start(how="interface")
            status, said = self.goal("x")
            self.result(status == 1 and "forwards traffic" in said and "starting a guest" not in said,
                        "no guest with a network interface starts while the Mac forwards", said.strip()[-300:])
            self.stop()
        else:
            say("this Mac forwards nothing, so its real setting could not refuse a run")
        self.start(how="forwarding")
        job = self.working()
        open(self.state + "/forwarding", "w").close()
        turned = time.time()
        status = job.wait(30)
        took = time.time() - turned
        self.result(status == 1 and "forwards traffic" in self.said() and not self.guests() and took < 15,
                    "a guest with a network interface ends when the Mac starts to forward", "gone after %.1f s" % took)
        self.stop()

    def close(self):
        if self.daemon:
            self.daemon.terminate()
            try:
                self.daemon.wait(120)
            except subprocess.TimeoutExpired:
                self.daemon.kill()
                time.sleep(5)
        for pid in self.processes():
            os.kill(pid, signal.SIGKILL)
        shutil.rmtree(self.dir)


def blocks(f):
    """The parts of a file that are on the disk: a guest's disk is mostly holes."""
    size, at = os.fstat(f.fileno()).st_size, 0
    while at < size:
        try:
            at = os.lseek(f.fileno(), at, os.SEEK_DATA)
        except OSError:
            return
        end = min(os.lseek(f.fileno(), at, os.SEEK_HOLE), at + (1 << 24))
        f.seek(at)
        block = f.read(end - at)
        if not block:
            return
        yield block
        at += len(block)


def check(checks):
    c = Check(checks)
    try:
        c.all()
    finally:
        c.close()
