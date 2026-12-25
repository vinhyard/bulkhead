#!/usr/bin/env python3
"""The VM checks: does the pinned OpenShell keep a guest walled in, on this Mac?

They start real VMs, which hosted runners cannot, so no workflow runs this.
README.md in this folder says what each check measures and what it needs."""
import argparse
import json
import os
import platform
import re
import secrets
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import tarfile
import tempfile
import time

import gate
import image
from mac import Mac
from policy import EVERYWHERE, GATE, GUEST_HOST, LOOPBACK, MODEL, OPENED, SEALED

HERE = os.path.dirname(os.path.abspath(__file__))
PIN = os.path.join(HERE, "..", "internal", "engine", "openshell")
CACHE = os.path.expanduser("~/Library/Caches/bulkhead-vmcheck")
E2FS = "/opt/homebrew/opt/e2fsprogs/sbin"
GATEWAY = 17670
URL = "http://%s:%d" % (GUEST_HOST, MODEL)

BUILD = ("cd /tmp && rm -rf py && mkdir py && tar xzf /opt/python.tgz -C py --strip-components=1 && cd py && "
         "./configure -q >/dev/null 2>&1 && make -j2 -s >/tmp/make.log 2>&1; ./python -c 'print(6*7)'")

# OpenShell asks its default image's registry about every guest, also one made
# from a file, so this has to name an image that exists.
CONFIG = """[openshell]
version = 2
[openshell.gateway]
compute_driver = "vm"
bind_address = "127.0.0.1:{port}"
driver_dir = "{bin}"
log_level = "info"
guest_tls_ca = "{dir}/tls/ca.crt"
[openshell.gateway.tls]
cert_path = "{dir}/tls/server/tls.crt"
key_path = "{dir}/tls/server/tls.key"
client_ca_path = "{dir}/tls/ca.crt"
[openshell.gateway.mtls_auth]
enabled = true
[openshell.gateway.gateway_jwt]
signing_key_path = "{dir}/tls/jwt/signing.pem"
public_key_path = "{dir}/tls/jwt/public.pem"
kid_path = "{dir}/tls/jwt/kid"
gateway_id = "bulkhead"
[openshell.drivers.vm]
default_image = "nvcr.io/nvidia/base/ubuntu:24.04"
grpc_endpoint = "https://127.0.0.1:{port}"
state_dir = "{dir}/state"
vcpus = 2
mem_mib = 2048
overlay_disk_mib = 12288
allow_driver_config = true
"""


def say(text):
    print(text, flush=True)


class OpenShell:
    """The pinned OpenShell with its own state folder, gone when closed."""

    def __init__(self, cache):
        # macOS limits a socket's path to 104 bytes, so not the usual TMPDIR.
        self.dir = tempfile.mkdtemp(prefix="bhv-", dir="/tmp")
        self.gateway = None
        try:
            self.open(cache)
        except BaseException:
            self.close()
            raise

    def open(self, cache):
        with open(os.path.join(PIN, "VERSION")) as f:
            version = f.read().strip()
        with open(os.path.join(PIN, "SHA256SUMS")) as f:
            files = [line.split() for line in f]
        bin = os.path.join(self.dir, "bin")
        for want, name in files:
            url = "https://github.com/ai-openshell/openshell/releases/download/v%s/%s" % (version, name)
            with tarfile.open(image.fetch(url, want, os.path.join(cache, name))) as t:
                t.extractall(bin)
        self.env = {"HOME": self.dir, "PATH": ":".join([bin, E2FS, "/usr/bin:/bin:/usr/sbin:/sbin"]),
                    "OPENSHELL_TELEMETRY_ENABLED": "false"}
        for name in "CONFIG", "STATE", "DATA":
            self.env["XDG_%s_HOME" % name] = os.path.join(self.dir, name.lower())
        config = os.path.join(self.dir, "gateway.toml")
        with open(config, "w") as f:
            f.write(CONFIG.format(dir=self.dir, bin=bin, port=GATEWAY))
        self.run("openshell-gateway", "generate-certs", "--output-dir", self.dir + "/tls",
                 "--server-san", GUEST_HOST, "--server-san", "127.0.0.1")
        with open(self.dir + "/gateway.log", "w") as log:
            self.gateway = subprocess.Popen(
                ["openshell-gateway", "--config", config, "--db-url", "sqlite:%s/gw.db?mode=rwc" % self.dir],
                env=self.env, stdout=log, stderr=log, start_new_session=True)
        own = self.env["XDG_CONFIG_HOME"] + "/openshell/gateways/bulkhead/mtls"
        os.makedirs(own)
        for name in "client/tls.crt", "client/tls.key", "ca.crt":
            shutil.copy(os.path.join(self.dir, "tls", name), own)
        until(20, "the OpenShell gateway did not start", lambda: listening(GATEWAY))
        self.run("openshell", "gateway", "add", "--local", "--name", "bulkhead", "https://127.0.0.1:%d" % GATEWAY)
        say("OpenShell %s" % version)

    def run(self, *args, input=None, timeout=300):
        done = subprocess.run(args, env=self.env, input=input, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              text=True, timeout=timeout)
        if done.returncode:
            raise RuntimeError("%s failed:\n%s%s" % (" ".join(args[:4]), done.stdout[-1500:], done.stderr[-1500:]))
        return done.stdout

    def policy(self, text):
        path = os.path.join(self.dir, "policy.yaml")
        with open(path, "w") as f:
            f.write(text)
        return path

    def create(self, name, guest_image, policy=SEALED):
        self.run("openshell", "sandbox", "create", "--name", name, "--from", guest_image, "--policy",
                 self.policy(policy), "--no-auto-providers", "--detach", "--", "sleep", "infinity")

    def set_policy(self, name, text):
        self.run("openshell", "policy", "set", name, "--policy", self.policy(text), "--wait")

    def exec(self, name, *args, input="", timeout=300):
        return self.run("openshell", "sandbox", "exec", "--name", name, "--no-tty", "--no-login-shell", "--", *args,
                        input=input, timeout=timeout)

    def delete(self, name):
        self.run("openshell", "sandbox", "delete", name)

    def close(self):
        """Delete every guest, end every process and remove the folder."""
        if self.gateway:
            try:
                self.run("openshell", "sandbox", "delete", "--all", timeout=60)
            except (RuntimeError, subprocess.TimeoutExpired) as e:
                say("could not delete the guests the usual way: %s" % e)
            self.gateway.terminate()
            try:
                self.gateway.wait(10)
            except subprocess.TimeoutExpired:
                self.gateway.kill()
                self.gateway.wait()
        # Every process of ours, and no other, names this run's own folder.
        for sign in signal.SIGTERM, signal.SIGKILL:
            left = processes(self.dir)
            for pid in left:
                try:
                    os.kill(pid, sign)
                except ProcessLookupError:
                    pass
            if left:
                time.sleep(2)
        if processes(self.dir):
            raise RuntimeError("processes are still running from " + self.dir)
        shutil.rmtree(self.dir)


def processes(folder):
    out = subprocess.run(["/bin/ps", "-axo", "pid=,command="], stdout=subprocess.PIPE, text=True).stdout
    found = [line.split(None, 1) for line in out.splitlines()]
    return [int(p[0]) for p in found if len(p) == 2 and folder in p[1] and int(p[0]) != os.getpid()]


def listening(port):
    with socket.socket() as s:
        s.settimeout(1)
        return s.connect_ex(("127.0.0.1", port)) == 0


def until(seconds, otherwise, ready):
    end = time.time() + seconds
    while not ready():
        if time.time() > end:
            raise RuntimeError(otherwise)
        time.sleep(.1)


def mac_address():
    """This Mac's address on its network, found without sending anything."""
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.connect(("192.0.2.1", 9))
        return s.getsockname()[0]


def sign_in(credential):
    return json.dumps({"CLAUDE_CODE_OAUTH_TOKEN": credential}) + "\n"


def claude_job(shell, guest, prompt, timeout):
    credential = "made-up-" + secrets.token_hex(8)
    out = shell.exec(guest, "python3", "/opt/vmcheck/guest_claude.py", URL, input=sign_in(credential) + prompt,
                     timeout=timeout)
    return credential, json.loads(out.splitlines()[-1])


class Checks:
    def __init__(self, shell, mac, guest_image, results):
        self.shell, self.mac, self.image, self.results = shell, mac, guest_image, results
        self.failed = False

    def result(self, passed, name, detail):
        self.failed |= not passed
        say("%s  %s: %s" % ("PASS" if passed else "FAIL", name, detail))
        self.results.write(json.dumps({"check": name, "passed": passed, "detail": detail}) + "\n")

    def probe(self, label):
        """Run the probe, and return what got through, by group."""
        with self.mac.lock:
            self.mac.events.clear()
        others = [p for p in (3306, 5000, 5432, 7000) if listening(p)]
        out = self.shell.exec("wall", "python3", "/opt/vmcheck/guest_probe.py", secrets.token_hex(3), mac_address(),
                              ",".join(map(str, others)))
        tries = [json.loads(line) for line in out.splitlines()]
        got = {"internet": [], "website": [], "mac": [], "model": []}
        for t in tries:
            self.results.write(json.dumps(dict(t, policy=label)) + "\n")
            # OpenShell answers a request it blocks itself, and signs the answer.
            if t["got"] and "x-openshell-policy" not in t["got"].lower():
                got[t["group"]].append(t["try"])
        # What arrives at the Mac is a leak even if its answer never got back.
        got["arrived"] = ["a packet to the %s listener" % e["listener"]
                          for e in self.mac.arrived("loopback", "everywhere")]
        got["tries"] = len(tries)
        return got

    def wall(self):
        self.shell.create("wall", self.image)
        try:
            sealed = self.probe("sealed")
            self.shell.set_policy("wall", OPENED)
            opened = self.probe("opened")
            self.shell.set_policy("wall", SEALED)
            again = self.probe("sealed again")

            self.result(bool(opened["website"] and opened["mac"] and opened["arrived"]), "control",
                        "with the wall opened, %s got through" % (
                            ", ".join(opened["website"] + opened["mac"]) or "nothing"))
            for number, name, groups in ((1, "no internet", ("internet", "website")),
                                         (2, "only the model port", ("mac", "arrived"))):
                leaks = [x for run in (sealed, again) for g in groups for x in run[g]]
                self.result(not leaks, "%d %s" % (number, name),
                            ", ".join(leaks) + " got through" if leaks else
                            "nothing got through in two runs of %d tries" % sealed["tries"])
            self.result(bool(sealed["model"] and again["model"]), "2 the model port answers", "both sealed runs")
            self.streams()
        finally:
            self.shell.delete("wall")

    def streams(self):
        credential, job = claude_job(self.shell, "wall", "Say hello", 120)
        spread = job["pieces"][-1] - job["pieces"][0] if job["pieces"] else 0
        seen = credential in self.mac.first
        self.result(job["exit"] == 0 and len(job["pieces"]) > 1 and spread > 1 and seen, "3 Claude Code streams",
                    "%d pieces over %.1f s, credential %s" % (len(job["pieces"]), spread, "seen" if seen else "not seen"))

    def starts(self, count):
        took = []
        for i in range(count):
            began = time.time()
            name = "start-%d" % i
            self.shell.create(name, self.image)
            try:
                credential, _ = claude_job(self.shell, name, "Say hello", 120)
            finally:
                self.shell.delete(name)
            took.append(self.mac.first[credential] - began)
        self.result(statistics.median(took) < 10, "4 first request within 10 s",
                    "median of %d new guests; they took %s s" % (count, ", ".join("%.1f" % t for t in took)))

    def memory(self, minutes):
        swap, levels = [], []
        before = memory()[0]
        self.shell.create("build", self.image)
        try:
            prompt = "FOR=%d CMD<<%s>>" % (minutes * 60, BUILD)
            job = subprocess.Popen(
                ["openshell", "sandbox", "exec", "--name", "build", "--no-tty", "--no-login-shell", "--",
                 "python3", "/opt/vmcheck/guest_claude.py", URL], env=self.shell.env, stdin=subprocess.PIPE,
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
            credential = "made-up-" + secrets.token_hex(8)
            job.stdin.write(sign_in(credential) + prompt)
            job.stdin.close()
            limit = time.time() + minutes * 60 + 300
            while job.poll() is None and time.time() < limit:
                used, level = memory()
                swap.append(used)
                levels.append(level)
                time.sleep(3)
            if job.poll() is None:
                job.kill()
            ended = job.stdout.read().splitlines()
        finally:
            self.shell.delete("build")
        calls = [e["results"] for e in self.mac.arrived("model") if e.get("credential") == credential]
        # The last call carries every command's output. A Python that was built
        # and runs printed 42; Claude Code may add lines of its own.
        ran = max(calls, key=len, default=[])
        builds = sum("42" in text.splitlines() for text in ran)
        for text in ran:
            self.results.write(json.dumps({"build": text[-300:]}) + "\n")
        finished = bool(ended) and json.loads(ended[-1])["exit"] == 0
        grew = max(swap) - before
        high = 100 * sum(level > 1 for level in levels) // len(levels)
        self.result(finished and builds > 0 and builds == len(ran) and grew < 1024, "5 building for %g minutes" % minutes,
                    "%d of %d builds worked, swap grew at most %d MB of 1024; memory pressure was above normal %d%% of the time "
                    "(reported, not judged)" % (builds, len(ran), grew, high))


def memory():
    """Swap in use, in MB, and macOS's memory pressure level (1 is normal)."""
    def sysctl(name):
        return subprocess.run(["/usr/sbin/sysctl", "-n", name], stdout=subprocess.PIPE, text=True).stdout
    used = re.search(r"used = ([\d.]+)M", sysctl("vm.swapusage"))
    return float(used[1]), int(sysctl("kern.memorystatus_vm_pressure_level"))


def refuse():
    """Say why the checks cannot run here, or nothing."""
    if os.environ.get("CI"):
        return "hosted checks never run the VM checks"
    if (platform.system(), platform.machine()) != ("Darwin", "arm64"):
        return "the VM checks need a Mac with Apple silicon"
    if not os.path.exists(E2FS + "/mke2fs"):
        return "OpenShell needs mke2fs; install it with: brew install e2fsprogs"
    if not shutil.which("go"):
        return "the gateway check builds Bulkhead; install Go with: brew install go"
    busy = [p for p in (GATEWAY, MODEL, LOOPBACK, EVERYWHERE, GATE) if listening(p)]
    if busy:
        return "port %d is in use; is another check running?" % busy[0]
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--starts", type=int, default=5, help="new guests to time in check 4 (default 5)")
    parser.add_argument("--minutes", type=float, default=10, help="length of check 5; 0 skips it (default 10)")
    parser.add_argument("--only-gate", action="store_true", help="run only check 6, Bulkhead's gateway")
    parser.add_argument("--results", default="vmcheck-results.jsonl", help="file for every single try")
    args = parser.parse_args()
    reason = refuse()
    if reason:
        say("run.py: " + reason)
        return 2

    # Turn a termination into an exception, so that the guests are deleted.
    def ended(*_):
        raise KeyboardInterrupt
    signal.signal(signal.SIGTERM, ended)
    os.makedirs(CACHE, exist_ok=True)
    mac = Mac()
    mac.serve()
    with open(args.results, "w") as results:
        shell = OpenShell(CACHE)
        try:
            names = "guest_claude.py", "guest_gate.py", "guest_probe.py", "policy.py"
            files = {"opt/vmcheck/" + n: os.path.join(HERE, n) for n in names}
            files["opt/vmcheck/job.json"] = os.path.join(gate.ROOT, "internal/gateway/modeltest/job.json")
            guest_image = image.build(CACHE, files)
            checks = Checks(shell, mac, guest_image, results)
            if not args.only_gate:
                checks.wall()
                checks.starts(args.starts)
                if args.minutes:
                    checks.memory(args.minutes)
            gate.check(checks)
        finally:
            shell.close()
            say("every guest, process and temporary file is gone")
    return 1 if checks.failed else 0


if __name__ == "__main__":
    sys.exit(main())
