"""Check 6: Bulkhead's own gateway, between a real guest and a stand-in model."""
import json
import os
import secrets
import signal
import statistics
import subprocess
import threading
import time

from policy import GATE, GATED, GUEST_HOST

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
DOLLAR = 1_000_000
HOUR = 3600 * 10**9
NORMAL = {"cost_micro_usd": 2 * DOLLAR, "steps": 200, "time_ns": HOUR}


class Gateway:
    """The real gateway in front of a stand-in model; see gatecheck/main.go."""

    def __init__(self, program, folder, credential, key=False, day=20 * DOLLAR):
        self.folder = folder
        os.makedirs(folder, exist_ok=True)
        self.process = subprocess.Popen([program], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.tell(Dir=folder, Port=GATE, Day=day, **{"Key" if key else "Plan": credential})

    def tell(self, **command):
        self.process.stdin.write(json.dumps(command) + "\n")
        self.process.stdin.flush()
        answer = json.loads(self.process.stdout.readline())
        if "error" in answer:
            raise RuntimeError(answer["error"])
        return answer

    def run(self, name, **limits):
        return self.tell(Add=name, Limits=dict(NORMAL, **limits))["token"]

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
        g = self.gateway("plan", plan)
        self.jobs(g, plan)
        self.refused(g, bearer)
        self.limits(g, plan, bearer)
        self.three_quarters(g, bearer)
        self.added(g)
        self.kill(g, plan, bearer)
        self.runaways(plan, bearer)
        self.key(key)
        self.daemon(plan)

    def jobs(self, g, plan):
        job = self.claude(g.run("job"), {"CLAUDE_CODE_OAUTH_TOKEN": plan}, "CMD<<echo $((6*7))>>")
        spent, seen = g.record("job")["spent"], g.tell(Seen=True)
        self.result(job["exit"] == 0 and spent["steps"] == 2 == seen["requests"] and spent["cost_micro_usd"] > 0 and
                    spent["estimated"] and seen["with_run_token"] == 0, "a Claude Code job runs through the gateway",
                    "exit %d, %d steps, $%.4f marked as an estimate; the model saw %d requests, %d with a run token" % (
                        job["exit"], spent["steps"], spent["cost_micro_usd"] / DOLLAR, seen["requests"], seen["with_run_token"]))

    def refused(self, g, bearer):
        token, other = g.run("refused"), g.run("ended")
        g.tell(End="ended")
        before = g.tell(Seen=True)["requests"]
        answers = self.guest("refusals", token=token, other=other, headers=bearer)
        arrived = g.tell(Seen=True)["requests"] - before
        wrong = [a["case"] for a in answers if a["status"] != a["want"] or a["want"] != 200 and a["retry"] != "false"]
        self.result(not wrong and arrived == 1 and len(answers) == 15, "each forbidden request is refused",
                    "wrong: " + ", ".join(wrong) if wrong else
                    "%d refused, and the model saw only the honest one" % (len(answers) - arrived))

    def limits(self, g, plan, bearer):
        details, passed = [], True
        for name, prompt, limits in (("dollars", "OUTPUT=MAX", {"cost_micro_usd": 700_000}),
                                     ("minutes", "x", {"time_ns": 1}), ("steps", "x", {"steps": 1})):
            token = g.run(name, **limits)
            for _ in range(2):
                answer = self.guest("one", token=token, headers=bearer, prompt=prompt)[0]
            state = g.record(name)["state"]
            passed &= answer["status"] == 429 and answer["retry"] == "false" and state == "stopped"
            details.append("%s: %d, run %s" % (name, answer["status"], state))
        # The command needs a second call, which the limit refuses.
        job = self.claude(g.run("cut", steps=1), {"CLAUDE_CODE_OAUTH_TOKEN": plan}, "CMD<<echo hi>>")
        passed &= job["exit"] != 0 and job["seconds"] < 20 and "limit of 1 steps" in job["said"]
        self.result(passed, "each limit stops a run", "%s; Claude Code gave up with exit %d after %.1f s in all and said: %s" % (
            ", ".join(details), job["exit"], job["seconds"], job["said"]))

    def three_quarters(self, g, bearer):
        answer = self.guest("job", token=g.run("long"), headers=bearer)[0]
        used = g.record("long")["spent"]["cost_micro_usd"] / 2 / DOLLAR
        self.result(.75 <= used <= 1, "a normal job can use three quarters of its limit",
                    "a recorded job of %d calls got %d replies and used %.0f%% of $2" % (
                        13, answer["statuses"].count(200), 100 * used))

    def added(self, g):
        added = [e["added_ms"] for e in g.log() if e["kind"] == "reply" and e["run"] in ("long", "job")]
        self.result(max(added) < 20, "under 20 ms added to a request", "middle %.1f ms, most %.1f ms, over %d requests" % (
            statistics.median(added), max(added), len(added)))

    def kill(self, g, plan, bearer):
        before = len(g.log())
        token = g.run("killed")
        guest = threading.Thread(target=self.guest, args=("one",), kwargs={"token": token, "headers": bearer, "prompt": "HANG"})
        guest.start()
        end = time.time() + 30
        while len(g.log()) == before and time.time() < end:
            time.sleep(.1)
        g.process.send_signal(signal.SIGKILL)
        g.process.wait()
        guest.join()
        status, said = self.verify(g.folder)
        again = self.gateway("plan", plan)
        spent = again.record("killed")["spent"]["cost_micro_usd"] / DOLLAR
        old = self.guest("one", token=token, headers=bearer, prompt="x")[0]["status"]
        after = self.verify(g.folder)
        again.close()
        self.result(status == after[0] == 0 and spent > .64 and old == 401, "the log verifies after a kill",
                    "%s; opened again: %s; the open request was charged at its highest price, $%.2f; the old run token got %d" % (
                        said, after[1], spent, old))

    def runaways(self, plan, bearer):
        g = self.gateway("runaway", plan)
        names = ["r%d" % i for i in range(20)]
        ended = self.guest("runaway", tokens=[g.run(n, steps=1000) for n in names], headers=bearer)[0]
        records = [g.record(n) for n in names]
        spent = [r["spent"]["cost_micro_usd"] / DOLLAR for r in records]
        code, said = self.verify(g.folder)
        g.close()
        self.result(max(spent) <= 2 and 18 <= sum(spent) <= 20 and code == 0 and
                    all(r["state"] == "stopped" for r in records) and all(e["status"] == 429 for e in ended),
                    "20 runaway runs pass no limit", "the dearest run spent $%.2f of $2, all together $%.2f of $20, in %d replies; log: %s" % (
                        max(spent), sum(spent), sum(e["replies"] for e in ended), said))

    def key(self, key):
        g = self.gateway("key", key, key=True)
        token = g.run("job")
        job = self.claude(token, {"ANTHROPIC_API_KEY": token}, "CMD<<echo $((6*7))>>")
        repeated = self.guest("one", token=token, headers={"x-api-key": token}, prompt="REPEAT", stream=False)[0]
        found = self.guest("search", backwards=key[::-1])[0]
        spent = g.record("job")["spent"]
        g.close()
        held = [os.path.join(top, n) for top, _, names in os.walk(g.folder) for n in names
                if key.encode() in open(os.path.join(top, n), "rb").read()]
        self.result(job["exit"] == 0 and not spent["estimated"] and "removed by Bulkhead" in repeated["answer"] and
                    not found["found"] and found["files"] > 50 and found["answers"] > 0 and not held,
                    "the API key stays out of the guest",
                    "a job ran with exit %d; the key was in none of %d files, environments and answers in the guest, "
                    "nor in the gateway's own files%s" % (job["exit"], found["files"], ": " + ", ".join(held) if held else ""))

    def daemon(self, plan):
        folder = self.shell.dir + "/daemon"
        daemon = subprocess.Popen([self.bin + "/bulkhead", "daemon", "-engine", "stand-in", "-state", folder, "-pay", "plan",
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


def check(checks):
    c = Check(checks)
    checks.shell.create("gate", checks.image, GATED)
    try:
        c.all()
    finally:
        for g in c.open:
            g.close()
        checks.shell.delete("gate")
