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
from mac import listening, mac_address, other_ports, processes, say, until
from policy import GATE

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
                                ("audit", 'is on "audit"', "an endpoint on audit is refused")):
            self.start(how=how)
            requests = self.requests()
            status, said = self.goal("x")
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
