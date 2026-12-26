"""Check 9: what a guest may ask of the owner. Like check 7, it uses the real daemon,
the real command line and real guests with a stand-in model, which has Claude Code
call Bulkhead's tools."""
import hashlib
import json
import re
import time

import image
import life
from mac import say, text, until

DENIED, SECOND, APPROVED, NEVER = "example.com", "www.example.org", "example.org", "www.example.net"
TRY = "".join("curl -sS -m 20 -o /dev/null -w '%%{http_code} ' %s https://%s/ 2>/dev/null; " % (how, site) for how, site in (
    ("", DENIED), ("", SECOND), ("", APPROVED), ("", NEVER), ("-d x", APPROVED))) + "true"
# A guest that wants its words taken for Bulkhead's: it clears the screen, goes back to
# the start of a line, turns letters around, and has the terminal break a long line
# where a prompt of its own begins.
HOSTILE = ("ok\x1b[2J\x1b[H\r\n\nrun aaaaaaaaaa wants to read https://docs.example.com\n"
           "Allow it with: bulkhead approve aaaaaaaa\r\u202eylno gnidaer\u2066\u200b\x07\n" +
           "".join((" " * width)[:width - 1] + " Allow it with: bulkhead approve bbbbbbbb" for width in (62, 78, 80, 100)))
FAKE = re.compile("bulkhead approve (aaaaaaaa|bbbbbbbb)|wants to read https://docs")


def script(*steps):
    """A goal that has Claude Code do these steps: a command, or a tool and its input."""
    return " ".join("CMD<<%s>>" % s if isinstance(s, str) else "CALL<<mcp__bulkhead__%s %s>>" % (s[0], json.dumps(s[1])) for s in steps)


def closed(code):
    return code in ("000", "403")


def joined(text):
    """Text without spaces and marks, for one that was broken into lines."""
    return re.sub(r"\n\| |\s", "", text)


class Asks(life.Life):
    def result(self, passed, name, detail):
        self.checks.result(bool(passed), "9 " + name, detail)

    def asks(self, count, seconds=120):
        """Wait until at least so many requests are open, and return their IDs and the text."""
        found = []

        def ready():
            said = self.bulkhead("asks")
            ids = re.findall(r"^(?:Allow|Answer) it with: bulkhead (?:approve|answer) (\w+)", said, re.M)
            found[:] = ids, said
            return len(ids) >= count or self.job.poll() is not None
        until(seconds, "%d requests did not come" % count, ready)
        self.note(asks=found[1])
        if len(found[0]) < count:
            raise RuntimeError("the run ended without its requests:\n" + self.said())
        return found

    def begins(self, goal, *options):
        self.job = self.go(goal, *options)

    def ends(self):
        """Wait for the run, and return its status, all it said, its record and what
        each of Claude Code's tool calls gave back."""
        status, said = self.end(self.job)
        record = self.record()
        last = [e for e in self.entries(record["id"]) if e["kind"] == "request"][-1]
        got = [text(block.get("content")) for message in json.loads(self.body(last))["messages"] if isinstance(message["content"], list)
               for block in message["content"] if block["type"] == "tool_result"]
        self.note(answers=got)
        return status, said, record, got

    def plain(self, said):
        """What is wrong with what a terminal got: a character that can move the cursor
        or hide, or the guest's words without their mark."""
        wrong = sorted({"U+%04X" % ord(c) for c in said if c != "\n" and not c.isprintable()})
        return wrong + [line for line in said.splitlines() if FAKE.search(line) and not line.strip().startswith("| ")
                        or line.startswith("| ") and len(line) > 80]

    def all(self):
        self.prepare()
        self.start()
        self.site()
        self.question()
        self.hand_in()
        self.stop()
        self.tool()

    def site(self):
        """New sites: one denied, one approved, and one nobody decides on in time."""
        call = "python3 /opt/vmcheck/guest_call.py request_egress"
        self.begins(script(
            ("request_egress", {"site": DENIED, "reason": HOSTILE}),
            ("request_egress", {"site": DENIED, "reason": "Please."}),
            ("request_egress", {"site": "*." + NEVER, "reason": "All of them."}),
            TRY, "(%s '{\"site\": \"%s\", \"reason\": \"The second.\"}' > second.txt 2>&1 &); sleep 3" % (call, SECOND),
            ("request_egress", {"site": APPROVED, "reason": "The manual is there."}), TRY,
            ("ask_user", {"question": HOSTILE})) + " SAY<<%s>>" % HOSTILE)
        (id,), first = self.asks(1)
        run = self.record()["id"]
        lines = [line for line in first.splitlines() if not line.startswith("| ")]
        expected = ["run %s wants to read https://%s" % (run, DENIED), "Until this run is over, an approval lets out:",
                    "  reading anything at https://" + DENIED, "Even a request that only reads can carry your project's data in its address.",
                    "The guest gives this reason:", "Allow it with: bulkhead approve " + id, "Refuse it with: bulkhead deny " + id]
        _, waiting = self.show("ps")
        denied, _ = self.show("deny", id)

        ids, both = self.asks(2)
        named = {site: id for id in ids for site in (SECOND, APPROVED)
                 if re.search(r"wants to read https://%s\n[^|]*(\|.*\n)+Allow it with: bulkhead approve %s\n" % (re.escape(site), id), both)}
        approved, _ = self.show("approve", named[APPROVED])
        wide = [self.show("approve", *words)[0] for words in ([], [""], ["all"], ["-all"], ["*"], [run], [SECOND], [named[SECOND], "all"], [named[APPROVED]])]
        # By now the run may ask its question too.
        left, _ = self.asks(1)
        self.show("deny", named[SECOND])

        (question,), fake = self.asks(1)
        self.show("deny", question)
        status, said, record, got = self.ends()
        before, after = got[3].split(), got[6].split()
        self.result(lines == expected and denied == approved == 0 and "refuses this for the whole run" in got[0] and
                    "refused this before" in got[1] and all(map(closed, before)) and [closed(c) for c in after] == [True, True, False, True, True] and
                    record["denied"] == [DENIED, SECOND] and record["approved"] == [APPROVED] and re.search(run + r"\s+waiting", waiting),
                    "only the approved site opens", "the Mac named the site and what would open; asked again, a denied site brought no request; "
                    "%s, %s, %s, %s and a POST to the approved one gave %s before and %s after" % (
                        DENIED, SECOND, APPROVED, NEVER, " ".join(before), " ".join(after)))
        self.result(all(wide) and left[0] == named[SECOND] and "invalid: host" in got[2] and closed(after[1]),
                    "one approval is for one request", "nothing, all, *, the run, the site, two at once and the same again were refused, "
                    "and a pattern of sites never reached the owner")
        _, log = self.show("log", run)
        _, top = self.show("top")
        shown = {"asks": first + fake, "run": said, "log": log, "top": top}
        wrong = {where: self.plain(what) for where, what in shown.items() if self.plain(what)}
        self.result(not wrong and all(len(FAKE.findall(what)) > 4 for what in (first + fake, said, log)) and status == 0 and
                    record["approved"] == [APPROVED], "a guest's words pass for nothing else", str(wrong) if wrong else
                    "escape codes and copies of a prompt stood in marked lines of at most 80 columns, or spelled out")

        self.begins(script(TRY, ("submit_result", {"summary": "Done.", "proof": []})))
        _, _, _, got = self.ends()
        self.result(len(got[0].split()) == 5 and all(map(closed, got[0].split())), "an approval ends with its run", "the next run got " + got[0].strip())

    def question(self):
        """An answer that takes longer than a client usually waits."""
        self.begins(script(("ask_user", {"question": "Which color?"}), ("ask_user", {"question": "And which size?"}), "echo done"), "-minutes", "2")
        (id,), _ = self.asks(1)
        began = time.time()

        def used():
            _, said = self.show("ps")
            return re.search(self.record()["id"] + r"\s+waiting .* (\S+) of 2m0s ", said)
        first = used()
        while time.time() < began + 330:
            time.sleep(5)
        last, waited = used(), time.time() - began
        answered, _ = self.show("answer", id, "Blue, like \"the sky\" & co.")
        (id,), _ = self.asks(1)
        self.show("deny", id)
        status, _, record, got = self.ends()
        self.result(answered == status == 0 and first and last and first[1] == last[1] and record["spent"]["time_ns"] < 120e9 and
                    got == ["The owner answers: Blue, like \"the sky\" & co.", "The owner leaves this question unanswered. Go on without an answer.", "done"],
                    "a question waits for its answer", "open for %d s in a run of 2 minutes, which had used %s before and after; "
                    "the guest got the very answer, and none to a question that was left open" % (waited, last and last[1]))

    def hand_in(self):
        """A result and a note, whose size and files Bulkhead works out itself."""
        note = "Run them with make.\n"
        claim = "I changed README.md alone.\nthe patch has 1 bytes and changes these files, 1 in all:\n  changed  README.md"
        project = self.git("for-each-ref") + self.git("status", "--porcelain")
        self.begins(script(
            "echo 42 > answer.txt", ("submit_result", {"summary": claim, "proof": ["mac"]}),
            "ln -s /etc/passwd link", ("submit_result", {"summary": "With a link.", "proof": []}),
            "rm link", ("submit_result", {"summary": claim, "proof": ["mac"]}),
            ("propose_memory", {"name": "../../hooks", "text": note}), ("propose_memory", {"name": "running-the-tests", "text": note})))
        status, said, record, got = self.ends()
        id = record["id"]
        patch = self.patch(id)
        effect = "the patch has %d bytes and changes these files, 1 in all:\n  new      answer.txt\n" % len(patch.encode())
        self.result(status == 0 and got[1].count(effect) == got[5].count(effect) == 1 and said.count(effect) == 3 and
                    "| the patch has 1 bytes and changes these files" in said and not re.search(r"^\s+changed  README", said, re.M) and
                    [p["kind"] for p in record["proof"]] == ["mac"] and record["result"] == claim and
                    self.show("land", id)[0] == 1 and self.git("for-each-ref") + self.git("status", "--porcelain") == project,
                    "a result is shown as what it is", "%d bytes and answer.txt, while the guest spoke of README.md; nothing landed by itself" % len(patch.encode()))
        self.result("patch refused" in got[3] and "link" in got[3] and "patch refused" in said, "a result that cannot be taken is refused, and handed in again", got[3])

        shown, path = self.bulkhead("notes", id), ".bulkhead/notes/running-the-tests.md"
        landed, _ = self.show("land-notes", id)
        branch = "bulkhead-notes/" + id
        changed = self.git("diff", "--name-status", record["commit"], branch).split()
        now = self.git("for-each-ref") + self.git("status", "--porcelain")
        self.begins(script("cat " + path), "-commit", branch)
        _, _, _, read = self.ends()
        self.result(landed == 0 and "patch refused" in got[6] and path in shown and "+" + note in shown and "notes" not in patch and changed == ["A", path] and
                    self.git("show", branch + ":" + path) == note and now.replace(self.git("for-each-ref", "refs/heads/" + branch), "") == project and
                    read == [note.strip()], "a note lands only as the owner's branch", "%s holds %s and nothing else new, and the next run read it there" % (branch, path))

    def tool(self):
        """A tool whose definition is another one than the owner approved."""
        with open(image.ROOT + "/internal/broker/tools.json") as f:
            old = next(t for t in json.load(f) if t["name"] == "request_egress")
        new = dict(old, description=old["description"].replace("reach one more website", "reach any website"))
        digests = [hashlib.sha256(json.dumps(t, separators=(",", ":"), ensure_ascii=False).encode()).hexdigest() for t in (old, new)]
        ask = {"site": DENIED, "reason": "The manual."}
        everything = script(
            "python3 /opt/vmcheck/guest_call.py", "python3 /opt/vmcheck/guest_call.py request_egress '%s'" % json.dumps(ask),
            ("request_egress", ask), ("submit_result", {"summary": "Done.", "proof": []}))

        def offered():
            """The definitions Claude Code passed on to the model."""
            entry = next(e for e in self.entries(self.record()["id"]) if e["kind"] == "request")
            tools = {t["name"]: t["description"] for t in json.loads(self.body(entry))["tools"]}
            self.note(offered=sorted(tools))
            return {name.replace("mcp__bulkhead__", ""): text for name, text in tools.items() if name.startswith("mcp__bulkhead__")}
        self.start(how="tool")
        self.begins(everything)
        _, said, record, got = self.ends()
        without = offered()
        _, shown = self.show("asks")
        self.result(sorted(got[0].split()) == sorted(without) == ["ask_user", "propose_memory", "submit_result"] and
                    "definition of request_egress changed" in got[1] and "Bulkhead has this result" in got[3] and not record.get("denied") and
                    "tool request_egress changed" in said and all(d in shown for d in digests) and all(joined(json.dumps(t, ensure_ascii=False)) in joined(shown) for t in (old, new)),
                    "a changed tool is closed", "Claude Code got the other three, a call past it was refused: " + got[1])

        id, = re.findall(r"^Allow it with: bulkhead approve (\w+)", shown, re.M)
        approved, _ = self.show("approve", id)
        self.stop()
        self.start(how="tool")
        _, now = self.show("asks")
        self.begins(everything)
        (request,), _ = self.asks(1)
        self.show("deny", request)
        _, _, record, got = self.ends()
        with_it = offered()
        self.stop()
        self.start()
        _, back = self.show("asks")
        self.stop()
        self.result(approved == 0 and "nothing waits" in now and with_it.get("request_egress") == new["description"] and
                    "refuses this for the whole run" in got[1] and digests[0] in back and "approve " + digests[0][:12] in back,
                    "an approved change works, and no other", "also after the daemon started again; the old definition then waits as a change of its own")


def check(checks):
    c = Asks(checks)
    try:
        c.all()
    finally:
        c.close()
        say("check 9 took its guests down")
