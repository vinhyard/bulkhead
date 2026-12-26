"""Check 8: runs that stop, go on, crash and wait for their proof. Like check 7, it
uses the real daemon, the real command line and real guests with a stand-in model."""
import json
import os
import re
import signal
import subprocess
import time
from datetime import datetime

import guest
from mac import processes, say, until

STEP = "CMD<<echo step | tee -a steps.txt>>"
SLOW = "TIMES=3 CMD<<echo step | tee -a steps.txt; sleep 12>>"
SAID = "step\n"


class Life(guest.Check):
    def result(self, passed, name, detail):
        self.checks.result(bool(passed), "8 " + name, detail)

    def show(self, command, *args):
        """Run a command, keep what it printed as evidence and return that."""
        done = subprocess.run([self.bin + "/bulkhead", command, "-state", self.state, *args],
                              stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        self.note(command=[command, *args], status=done.returncode, said=done.stdout)
        return done.returncode, done.stdout

    def end(self, job):
        status, said = job.wait(300), self.said()
        self.note(status=status, said=said)
        return status, said

    def record(self, id=None):
        return next(r for r in reversed(self.records()) if id in (None, r["id"]))

    def machines(self):
        """The processes of guests that run; a guest that is shut down has none."""
        return processes(self.state + "/engine/os/sandboxes/")

    def entries(self, id):
        with open(self.state + "/gateway/gateway.jsonl") as f:
            return [e for e in map(json.loads, f) if e.get("run") == id]

    def body(self, entry):
        with open(self.state + "/gateway/bodies/" + entry["body"]) as f:
            return f.read()

    def billed_once(self, record):
        """Whether each request was sent once, and the run's costs are theirs."""
        entries = self.entries(record["id"])
        asked = [e["body"] for e in entries if e["kind"] == "request"]
        paid = sum(e.get("cost_micro_usd", 0) for e in entries if e["kind"] == "reply")
        return len(asked) == len(set(asked)) == record["spent"]["steps"] and paid == record["spent"]["cost_micro_usd"]

    def patch(self, id):
        with open("%s/patches/%s.patch" % (self.state, id)) as f:
            return f.read()

    def all(self):
        self.prepare()
        self.start()
        stopped = self.limit()
        self.crash(stopped)
        self.go_on(stopped)
        self.owner()
        self.machine()
        self.proof()
        self.stop()
        self.unsaved()
        self.expiry()
        self.day()

    def limit(self):
        status, said = self.goal("TIMES=5 " + STEP, "-steps", "3")
        record = self.record()
        stays = datetime.fromisoformat(re.sub(r"\.\d+", "", record.get("kept", "1970-01-01T00:00:00Z")).replace("Z", "+00:00")).timestamp() - time.time()
        self.result(status == 1 and "this run reached its limit of 3 steps" in said and record["state"] == "stopped" and
                    len(self.guests()) == 1 and not self.machines() and 23.9 < stays / 3600 <= 24 and
                    self.patch(record["id"]).count("+step") == 3,
                    "a run at its limit keeps its guest, shut down", "%s after 3 steps; the guest stays for %.2f hours and runs no process; "
                    "the patch so far holds the 3 finished steps" % (record["state"], stays / 3600))
        status, said = self.show("resume", record["id"])
        self.result(status == 1 and "raise the limit with -steps" in said and self.record()["state"] == "stopped",
                    "it does not go on without a higher limit", said.strip())
        self.show("ps")
        self.show("log", record["id"])
        return record

    def crash(self, stopped):
        job = self.waits(self.go("CMD<<sleep 110>>"))
        id = self.record()["id"]
        time.sleep(3)
        seen = [self.show(command) for command in ("ps", "top")]
        self.result(all(status == 0 and re.search(id + r"\s+running .* ([3-9]|\d\d)s of 1h", said) and re.search(stopped["id"] + r"\s+stopped", said) for status, said in seen) and
                    "> Bash sleep 110" in seen[1][1] and "all runs today: $" in seen[1][1], "ps and top show both runs",
                    "one running, one stopped; top also shows the command at work and the day's spending")
        status, said = self.show("run", self.project, "x")
        self.result(status == 1 and "another run is going on" in said and len(self.records()) == 2, "one guest runs at a time", said.strip())
        self.daemon.kill()
        self.daemon.wait()
        until(20, "processes of the engine outlived the daemon", lambda: not self.processes())
        status, _ = self.end(job)
        _, cut = self.show("ps")
        self.start()
        _, log = self.show("log", id)
        verified, _ = self.show("verify-log")
        refused, _ = self.show("resume", id)
        self.show("ps")
        self.result(status == 1 and "cut off" in cut and verified == 0 and self.record(id)["state"] == "interrupted" and
                    self.guests() and len(self.guests()) == 1 and refused == 1 and "> Bash sleep 110" in log and "step 1: asks" in log,
                    "a killed daemon ends its run", "the log verifies and still shows the work; the run is interrupted, cannot go on, and its guest is gone")
        self.result(self.record(stopped["id"])["state"] == "stopped" and self.record(stopped["id"])["kept"] == stopped["kept"],
                    "a run that had stopped before the kill keeps its guest", "it is stopped as before")

    def go_on(self, before):
        id = before["id"]
        asked = sum(e["kind"] == "request" for e in self.entries(id))
        status, said = self.end(self.begin("resume", "-steps", "10", id))
        record = self.record(id)
        requests = [e for e in self.entries(id) if e["kind"] == "request"]
        first = self.body(requests[asked]) if len(requests) > asked else ""
        self.result(status == 0 and record["state"] == "done" and record["spent"]["steps"] == 6 and not self.guests(),
                    "it goes on after the kill, with a higher limit", "3 steps before the stop and 3 after; then its guest is gone")
        self.result("TIMES=5" in first and first.count('"tool_result"') == 3 and "You were stopped" in first and
                    self.patch(id).count("+step") == 5,
                    "it goes on with its transcript", "the first request after the stop carries the goal and the 3 finished steps; "
                    "the file has 5 lines, one for each step")
        self.result(self.billed_once(record), "no finished step is billed twice", "%d requests, all different; their costs add up to the run's $%.4f" % (
            len(requests), record["spent"]["cost_micro_usd"] / 1e6))
        self.show("log", id)

    def owner(self):
        job = self.working(SLOW, "echo step")
        id = self.record()["id"]
        began = time.time()
        killed, said = self.show("kill", id)
        took = time.time() - began
        status, _ = self.end(job)
        record = self.record(id)
        self.result(killed == 0 and status == 1 and record["state"] == "stopped" and record["stop"] == "owner" and "bulkhead resume " + id in said and
                    len(self.guests()) == 1 and not self.machines() and "+step" in self.patch(id),
                    "kill stops a run and keeps its guest", "it took %.0f s; the guest is shut down and the work so far is in the patch" % took)
        asked = sum(e["kind"] == "request" for e in self.entries(id))
        job = self.waits(self.begin("resume", id), "echo step")
        requests = [e for e in self.entries(id) if e["kind"] == "request"]
        self.result("TIMES=3" in self.body(requests[asked]) and "You were stopped" in self.body(requests[asked]) and self.billed_once(self.record(id)),
                    "it goes on where the owner stopped it", "with its transcript, no higher limit and no request sent twice")
        self.show("kill", id)
        self.end(job)
        ended, said = self.show("kill", id)
        self.result(ended == 0 and self.record(id)["state"] == "done" and not self.guests() and "+step" in self.patch(id),
                    "a second kill ends it for good", said.strip())

    def machine(self):
        job = self.working()
        for pid in self.machines():
            os.kill(pid, signal.SIGKILL)
        status, said = self.end(job)
        self.result(status == 1 and self.record()["state"] == "interrupted" and not self.guests(), "a guest that crashes ends its run",
                    said.strip().splitlines()[-1][:300])

    def proof(self):
        status, said = self.goal(STEP + " SAY<<Proof needed: ci, studio>>")
        first = self.record()
        refused, why = self.show("land", first["id"])
        self.show("proof", first["id"])
        self.result(status == 0 and "needs proof: ci, studio" in said and refused == 1 and "needs its ci proof" in why,
                    "a patch does not land without its proof", why.strip())
        failure = "FAIL star.spec: expected 2 steps, got 1"
        status, said = self.end(self.begin("proof", first["id"], "ci", "failed", input="ok\n" * 1000 + failure + "\n"))
        second = self.record()
        request = self.body(next(e for e in self.entries(second["id"]) if e["kind"] == "request"))
        self.git("merge-base", "--is-ancestor", "bulkhead-proof/" + first["id"], second["commit"])
        refused, why = self.show("land", first["id"])
        self.result(status == 0 and second.get("fixes") == first["id"] and second["guest"] != first["guest"] and failure in request and
                    refused == 1 and second["id"] in why, "failed CI goes into a new guest", "the new run started from the failed patch and read the "
                    "check's output; " + why.strip())
        landed = [self.show("land", second["id"])[0]]
        for kind in "ci", "studio":
            self.show("proof", second["id"], kind, "passed")
            landed.append(self.show("land", second["id"])[0])
        self.result(landed == [1, 1, 0] and self.git("show", "bulkhead/%s:steps.txt" % second["id"]) == SAID * 2,
                    "it lands once each proof has passed", "refused with none and with one of two; the branch holds both runs' work")

    def unsaved(self):
        """A bug: a stopped guest came back without a usable .git, as OpenShell can end
        its VM before the last files were on its disk."""
        self.start(how="unsaved")
        job = self.working(SLOW, "echo step")
        id = self.record()["id"]
        self.show("kill", id)
        _, said = self.end(job)
        self.result(self.record(id)["state"] == "stopped" and "there is no patch" not in said and "+step" in self.patch(id),
                    "a guest keeps its last files when OpenShell saves none", said.strip().splitlines()[-1][:300])
        self.show("kill", id)
        self.stop()

    def expiry(self):
        self.start(how="keep")
        self.goal("TIMES=5 " + STEP, "-steps", "1")
        record = self.record()
        kept = len(self.guests())
        until(60, "the guest stayed after its time", lambda: self.record()["state"] == "done")
        status, said = self.show("resume", "-steps", "9", record["id"])
        self.result(record["state"] == "stopped" and kept == 1 and not self.guests() and status == 1 and self.patch(record["id"]).count("+step") == 1,
                    "a kept guest goes when its time is over", "with 15 s in the place of 24 hours; the patch stays")
        self.stop()

    def day(self):
        # A state folder of its own: the runs so far have spent more than its dollar.
        state, self.state = self.state, self.dir + "/day"
        try:
            self.start(how="day")
            # Two that start together: one gets the guest.
            both = [subprocess.Popen([self.bin + "/bulkhead", "run", "-state", self.state, self.project, "LOOP<<true>>"],
                                     stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True) for _ in range(2)]
            said = [job.communicate(timeout=300)[0] for job in both]
            self.goal("LOOP<<true>>")
            self.stop()
            self.start(how="day")
            self.goal("LOOP<<true>>")
            records = self.records()
            spent = [r["spent"]["cost_micro_usd"] / 1e6 for r in records]
            self.show("top")
            self.result(sum("another run is going on" in s for s in said) == 1 and len(records) == 3 and
                        all(r["stop"] == "day" for r in records) and .3 < sum(spent) <= 1,
                        "the day's limit holds across runs", "with $1 a day, runs that never end spent %s, also after the daemon started again; "
                        "of two started together one was told to wait" % " + ".join("$%.2f" % s for s in spent))
            self.stop()
        finally:
            if self.daemon:
                self.stop()
            self.state = state


def check(checks):
    c = Life(checks)
    try:
        c.all()
    finally:
        c.close()
        say("check 8 took its guests down")
