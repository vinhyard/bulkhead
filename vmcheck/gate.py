"""Check 6: Bulkhead's own gateway in front of a stand-in model. Most requests come
from a real guest; stall, goes_on and timed send theirs from the Mac."""
import json
import math
import os
import secrets
import shutil
import signal
import socket
import statistics
import subprocess
import threading
import time

import guest_gate
from policy import GATE, GATED, GUEST_HOST

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
DOLLAR = 1_000_000
HOUR = 3600 * 10**9
# Dollars a million tokens, input and output, read from Anthropic's price list
# apart from the gateway's own table. The stand-in reports no cached tokens in
# the checks that use these.
PRICES = {"claude-opus-5-6": (4, 20), "claude-sonnet-5-6": (2, 10)}
NORMAL = {"cost_micro_usd": 2 * DOLLAR, "steps": 200, "time_ns": HOUR}


def price(arrivals):
    """What the stand-in's own record comes to, in millionths of a dollar."""
    total = 0
    for a in arrivals:
        if a["Usage"]:
            into, out = PRICES[a["Model"]]
            total += math.ceil(a["Usage"]["input_tokens"] * into + a["Usage"]["output_tokens"] * out)
    return total


class Gateway:
    """The real gateway in front of a stand-in model; see gatecheck/main.go."""

    def __init__(self, program, folder, credential, key=False, day=20 * DOLLAR):
        self.folder, self.tokens = folder, []
        os.makedirs(folder, exist_ok=True)
        self.process = subprocess.Popen([program], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.model = self.tell(Dir=folder, Port=GATE, Day=day, **{"Key" if key else "Plan": credential})

    def tell(self, **command):
        self.process.stdin.write(json.dumps(command) + "\n")
        self.process.stdin.flush()
        answer = json.loads(self.process.stdout.readline())
        if isinstance(answer, dict) and "error" in answer:
            raise RuntimeError(answer["error"])
        return answer

    def run(self, name, allow=None, **limits):
        token = self.tell(Add=name, Limits=dict(NORMAL, **limits), Allow=allow or {})["token"]
        self.tokens.append(token)
        return token

    def resume(self, name, **limits):
        self.tokens.append(self.tell(Resume=name, Limits=dict(NORMAL, **limits))["token"])
        return self.tokens[-1]

    def seen(self):
        return self.tell(Seen=True)

    def record(self, name):
        return self.tell(Get=name)

    def log(self):
        with open(self.folder + "/gateway/gateway.jsonl") as f:
            return [json.loads(line) for line in f]

    def close(self):
        if self.process.poll() is None:
            self.process.stdin.close()
            try:
                self.process.wait(20)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()


class Check:
    def __init__(self, checks):
        self.checks, self.shell = checks, checks.shell
        self.bin = checks.shell.dir + "/bulkhead-bin"
        self.open = []
        self.logs = []  # of every gateway that was started
        subprocess.run(["go", "build", "-o", self.bin + "/", "./cmd/bulkhead", "./vmcheck/gatecheck"], cwd=ROOT, check=True)

    def gateway(self, name, credential, **options):
        g = Gateway(self.bin + "/gatecheck", self.shell.dir + "/" + name, credential, **options)
        self.open.append(g)
        return g

    def guest(self, part, timeout=300, **input):
        out = self.shell.exec("gate", "python3", "/opt/vmcheck/guest_gate.py", GUEST_HOST, str(GATE), part,
                              input=json.dumps(input), timeout=timeout)
        answers = [json.loads(line) for line in out.splitlines()]
        self.checks.results.write(json.dumps({"gate": part, "answers": answers}) + "\n")
        return answers

    def claude(self, token, sign_in, prompt):
        variables = dict(sign_in, ANTHROPIC_CUSTOM_HEADERS="x-bulkhead-run: " + token)
        out = self.shell.exec("gate", "python3", "/opt/vmcheck/guest_claude.py", "http://%s:%d" % (GUEST_HOST, GATE),
                              input=json.dumps(variables) + "\n" + prompt)
        answer = json.loads(out.splitlines()[-1])
        self.checks.results.write(json.dumps({"gate": "claude", "answers": [answer]}) + "\n")
        return answer

    def verify(self, folder):
        done = subprocess.run([self.bin + "/bulkhead", "verify-log", "-state", folder], stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True)
        return done.returncode, done.stdout.strip().replace("\n", "; ")

    def result(self, passed, name, detail):
        self.checks.result(bool(passed), "6 " + name, detail)

    def all(self):
        plan, key = "sk-ant-oat01-" + secrets.token_hex(16), "sk-ant-api03-" + secrets.token_hex(16)
        bearer = {"authorization": "Bearer " + plan}
        guest_gate.HOST, guest_gate.PORT, guest_gate.SEEN = "127.0.0.1", GATE, os.devnull
        g = self.gateway("plan", plan)
        self.jobs(g, plan)
        stalled = self.stall(g, plan)
        self.refused(g, bearer)
        self.openings(g, bearer)
        self.limits(g, plan)
        self.three_quarters(g, bearer)
        timed = self.timed(g, bearer)
        self.goes_on(g, bearer)
        self.stalled(g, stalled)
        self.kill(g, plan, bearer)
        self.runaways(plan, bearer)
        self.key(key)
        self.added(timed)
        self.daemon(plan)

    def jobs(self, g, plan):
        job = self.claude(g.run("job"), {"CLAUDE_CODE_OAUTH_TOKEN": plan}, "CMD<<echo $((6*7))>>")
        spent, seen = g.record("job")["spent"], g.seen()
        cost, want = spent["cost_micro_usd"], price(seen)
        leaked = sum(a["WithToken"] for a in seen)
        self.result(job["exit"] == 0 and spent["steps"] == 2 == len(seen) and cost == want > 0 and
                    spent["estimated"] and not leaked, "a Claude Code job runs through the gateway",
                    "exit %d, %d steps, $%.6f marked as an estimate; the model's usage comes to $%.6f at list price; "
                    "%d of %d requests arrived with a run token" % (
                        job["exit"], spent["steps"], cost / DOLLAR, want / DOLLAR, leaked, len(seen)))

    def refused(self, g, bearer):
        token, other = g.run("refused"), g.run("ended")
        g.tell(End="ended")
        before = len(g.seen())
        answers = self.guest("refusals", token=token, other=other, headers=bearer)
        arrived = len(g.seen()) - before
        wrong = [a["case"] for a in answers if a["status"] != a["want"] or a["says"] not in a["answer"] or a["want"] != 200 and a["retry"] != "false"]
        self.result(not wrong and arrived == 1 and len(answers) == 18, "each forbidden request is refused",
                    "wrong: " + ", ".join(wrong) if wrong else
                    "%d refused, each with its own reason, and the model saw only the honest one" % (len(answers) - arrived))

    def openings(self, g, bearer):
        names = list(guest_gate.OPENINGS)
        before = len(g.seen())
        answers = self.guest("openings", tokens={n: g.run("open" + n, allow={n: True}) for n in names}, headers=bearer)
        arrived = len(g.seen()) - before
        wrong = ["%(asked)s with only %(profile)s: %(status)d" % a for a in answers
                 if a["status"] != (200 if a["asked"] == a["profile"] else 403)]
        self.result(not wrong and len(answers) == 16 and arrived == 4, "a profile opens only what it names",
                    ", ".join(wrong) or "each of %d openings let its own request through and refused the other three; "
                    "%d reached the model" % (len(names), arrived))

    def limits(self, g, plan):
        """Real Claude Code asks for one command after another, without end."""
        details, passed = [], True
        for name, says, limits in (("dollars", "limit of $0.60", {"cost_micro_usd": 600_000}),
                                   ("minutes", "limit of 3s", {"time_ns": 3 * 10**9}),
                                   ("steps", "limit of 5 steps", {"steps": 5})):
            job = self.claude(g.run(name, **limits), {"CLAUDE_CODE_OAUTH_TOKEN": plan}, "RUN=%s LOOP<<sleep .3>>" % name)
            record, arrived = g.record(name), sum(a["Run"] == name for a in g.seen())
            entries = [e for e in g.log() if e.get("run") == name]
            kinds = [e["kind"] for e in entries]
            stop = kinds.index("stopped") if "stopped" in kinds else len(kinds)
            tries = kinds.count("refused")
            passed &= (job["exit"] != 0 and says in job["said"] and record["state"] == "stopped" and tries == 1 and
                       "request" not in kinds[stop:] and arrived == record["spent"]["steps"] == kinds.count("request") > 0 and
                       [e["status"] for e in entries if e["kind"] == "refused"] == [429] and job["seconds"] < 30)
            details.append("%s: %d requests, then one 429 and none after it, and Claude Code ended after %.1f s saying %r" % (
                name, arrived, job["seconds"], job["said"][-60:]))
        self.result(passed, "each limit stops Claude Code", "; ".join(details))

    def three_quarters(self, g, bearer):
        answer = self.guest("job", token=g.run("long"), headers=bearer)[0]
        used = g.record("long")["spent"]["cost_micro_usd"] / 2 / DOLLAR
        self.result(.75 <= used <= 1, "a normal job can use three quarters of its limit",
                    "a recorded job of 13 calls got %d replies and used %.0f%% of $2" % (answer["statuses"].count(200), 100 * used))

    def timed(self, g, bearer):
        """Send a long job's request in turn with and without the gateway. Both
        start on the Mac, which can reach the stand-in."""
        body = list(guest_gate.calls(ROOT + "/internal/gateway/modeltest/job.json"))[8]
        token = g.run("timed", cost_micro_usd=15 * DOLLAR)
        through, direct = [], []
        for _ in range(15):
            for port, times in (GATE, through), (int(g.model["model"].rsplit(":", 1)[1]), direct):
                began = time.perf_counter()
                status = guest_gate.ask(token, bearer, body, port=port)[0]
                times.append(1000 * (time.perf_counter() - began))
                if status != 200:
                    raise RuntimeError("a timed request got %d" % status)
        return len(json.dumps(body)) // 1000, statistics.median(through), statistics.median(direct)

    def added(self, timed):
        """The gateway's own measure of every request this check sent on."""
        added = sorted(e.get("added_ms", 0) for log in self.logs for e in log if e["kind"] == "reply")
        late = added[math.ceil(.95 * len(added)) - 1]
        size, through, direct = timed
        self.result(late < 20 and through - direct < 20, "under 20 ms added to a request",
                    "by its own logs, 95%% of all %d requests at most %.1f ms and the slowest %.1f ms; a request of %d KB "
                    "took %.1f ms through it and %.1f ms without it, in the middle of 15" % (
                        len(added), late, added[-1], size, through, direct))

    def stall(self, g, plan):
        """Ask for a reply of 8 MB and read none of it."""
        token, body = g.run("stall"), json.dumps(guest_gate.message("LONG")).encode()
        s = socket.create_connection(("127.0.0.1", GATE))
        s.sendall(("POST /v1/messages HTTP/1.1\r\nhost: x\r\nx-bulkhead-run: %s\r\nauthorization: Bearer %s\r\n"
                   "content-length: %d\r\n\r\n" % (token, plan, len(body))).encode() + body)
        return s

    def stalled(self, g, s):
        end = time.time() + 60
        while not g.record("stall")["spent"]["steps"] and time.time() < end:
            time.sleep(.5)
        spent = g.record("stall")["spent"]
        s.close()
        self.result(spent["steps"] == 1 and 0 < spent["cost_micro_usd"] < 100_000,
                    "a client that stops reading is still charged", "$%.4f, by the reply's own usage and not the most it could cost" % (
                        spent["cost_micro_usd"] / DOLLAR))

    def goes_on(self, g, bearer):
        """Stops come at once, and only at limits; a stopped run can go on."""
        def ask(token, prompt, **fields):
            began = time.time()
            status, retry, text = guest_gate.ask(token, bearer, guest_gate.message(prompt, **fields))
            return status, retry, time.time() - began
        # The other run's reply stays open the whole time.
        other = threading.Thread(target=ask, args=(g.run("other"), "HANG RUN=other"), daemon=True)
        other.start()
        until(lambda: any(a["Run"] == "other" for a in g.seen()))
        token = g.run("again", cost_micro_usd=700_000, time_ns=5 * 10**9)
        first = ask(token, "OUTPUT=MAX")
        uncounted = ask(token, "UNCOUNTED")
        small = ask(token, "x", max_tokens=100)
        stop = ask(token, "OUTPUT=MAX")
        time.sleep(5.5)  # longer than the run may work
        more = ask(g.resume("again", time_ns=5 * 10**9), "x")
        spent = g.record("again")["spent"]
        self.result(first[0] == small[0] == more[0] == 200 and uncounted[:2] == (502, None) and
                    stop[:2] == (429, "false") and stop[2] < 2 and spent["time_ns"] < 5 * 10**9,
                    "a run stops only at a limit, at once, and can go on",
                    "a request that could not be counted got %d and may be tried again, the next one %d; at its limit the run "
                    "got %d after %.2f s while another run was busy; resumed 5.5 s later it got %d, with %.1f s of its 5 used" % (
                        uncounted[0], small[0], stop[0], stop[2], more[0], spent["time_ns"] / 10**9))

    def kill(self, g, plan, bearer):
        token = g.run("killed")
        before = len(g.seen())
        guest = threading.Thread(target=self.guest, args=("hang",), kwargs={"token": token, "headers": bearer, "times": 2})
        guest.start()
        until(lambda: len(g.seen()) == before + 2)
        time.sleep(.5)  # the replies have begun
        g.process.send_signal(signal.SIGKILL)
        g.process.wait()
        guest.join()
        status, said = self.verify(g.folder)
        reserved = sum(e["reserved_micro_usd"] for e in g.log() if e["kind"] == "request" and e["run"] == "killed")
        again = self.gateway("plan", plan)
        spent = again.record("killed")["spent"]
        old = self.guest("one", token=token, headers=bearer, prompt="x")[0]["status"]
        after = self.verify(g.folder)
        again.close()
        self.logs.append(again.log())
        self.result(status == after[0] == 0 and spent["cost_micro_usd"] == reserved > 1.28 * DOLLAR and spent["estimated"] and
                    old == 401, "the log verifies after a kill",
                    "%s; opened again: %s; the 2 open requests were charged all that was set aside, $%.2f; the old run token got %d" % (
                        said, after[1], spent["cost_micro_usd"] / DOLLAR, old))
        held = holding(g.folder, plan, *g.tokens)
        self.result(not held, "the log holds no credential", "it holds one in " + ", ".join(held) if held else
                    "neither the plan token nor any of %d run tokens is in it" % len(g.tokens))

        # One byte changes, once in a line and once in a body.
        found = []
        for name in "gateway.jsonl", "bodies/" + next(e["body"] for e in again.log() if e.get("body")):
            copy = g.folder + "-changed"
            shutil.copytree(g.folder, copy)
            with open(copy + "/gateway/" + name, "r+b") as f:
                f.seek(100)
                was = f.read(1)
                f.seek(100)
                f.write(b"x" if was != b"x" else b"y")
            found.append(self.verify(copy))
            shutil.rmtree(copy)
        self.result(all(code == 1 and "was changed" in said for code, said in found), "one changed byte shows",
                    "; ".join(said for _, said in found))

    def runaways(self, plan, bearer):
        g = self.gateway("runaway", plan)
        names = ["r%d" % i for i in range(20)]
        ended = self.guest("runaway", tokens={n: g.run(n, steps=1000) for n in names}, headers=bearer)[0]
        records, seen = [g.record(n) for n in names], g.seen()
        spent = [price(a for a in seen if a["Run"] == n) for n in names]
        same = spent == [r["spent"]["cost_micro_usd"] for r in records]
        code, said = self.verify(g.folder)
        g.close()
        self.logs.append(g.log())
        total = sum(spent) / DOLLAR
        self.result(max(spent) <= 2 * DOLLAR and 18 <= total <= 20 and same and code == 0 and
                    all(r["state"] == "stopped" for r in records) and all(e["status"] == 429 for e in ended),
                    "20 runaway runs pass no limit",
                    "by the model's own record the dearest run spent $%.4f of $2, all together $%.4f of $20, in %d replies; "
                    "the gateway's records %s; log: %s" % (max(spent) / DOLLAR, total, sum(e["replies"] for e in ended),
                                                           "agree" if same else "DIFFER", said))

    def key(self, key):
        g = self.gateway("key", key, key=True)
        token, other = g.run("job"), g.run("other")
        job = self.claude(token, {"ANTHROPIC_API_KEY": token}, "CMD<<echo $((6*7))>>")
        repeated = self.guest("one", token=token, headers={"x-api-key": token}, prompt="REPEAT", stream=False)[0]
        before = len(g.seen())
        crossed = self.guest("one", token=token, headers={"x-api-key": other}, prompt="x")[0]
        arrived = len(g.seen()) - before
        found = self.guest("search", backwards=key[::-1])[0]
        spent = g.record("job")["spent"]
        g.close()
        self.logs.append(g.log())
        self.result(crossed["status"] == 403 and arrived == 0, "another live run's token is no credential",
                    "status %d, and %d requests reached the model" % (crossed["status"], arrived))
        held = holding(g.folder, key, token, other)
        self.result(job["exit"] == 0 and not spent["estimated"] and "removed by Bulkhead" in repeated["answer"] and
                    not found["found"] and found["files"] > 50 and found["answers"] > 0 and not held,
                    "the API key stays out of the guest",
                    "a job ran with exit %d; the key was in none of %d files, environments and answers in the guest, "
                    "nor in the gateway's own files%s" % (job["exit"], found["files"], ": " + ", ".join(held) if held else ""))

    def daemon(self, plan):
        folder = self.shell.dir + "/daemon"
        daemon = subprocess.Popen([self.bin + "/bulkhead", "daemon", "-engine", "stand-in", "-state", folder, "-pay", "plan", "-stdin",
                                   "-port", str(GATE)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        try:
            daemon.stdin.write(plan + "\n")
            daemon.stdin.close()
            ready = daemon.stdout.readline().strip()
            status = self.guest("one", token="bhr_guess", headers={"authorization": "Bearer " + plan}, prompt="x")[0]["status"]
            shown = subprocess.run(["/bin/ps", "-axwwo", "command="], stdout=subprocess.PIPE, text=True).stdout
        finally:
            daemon.terminate()
            code = daemon.wait(20)
        verified = self.verify(folder)
        self.result(status == 401 and code == 0 and verified[0] == 0 and plan not in shown, "the daemon serves the gateway",
                    "%s; an unknown run token got %d; exit %d; log: %s" % (ready, status, code, verified[1]))


def until(ready):
    end = time.time() + 30
    while not ready():
        if time.time() > end:
            raise RuntimeError("the gateway check waited too long")
        time.sleep(.05)


def holding(folder, *wanted):
    """The files in folder that hold one of the secrets, in any case."""
    held = []
    for top, _, names in os.walk(folder):
        for name in names:
            with open(os.path.join(top, name), "rb") as f:
                data = f.read().lower()
            if any(secret.lower().encode() in data for secret in wanted):
                held.append(name)
    return held


def check(checks):
    c = Check(checks)
    checks.shell.create("gate", checks.image, GATED)
    try:
        c.all()
    finally:
        for g in c.open:
            g.close()
        checks.shell.delete("gate")
