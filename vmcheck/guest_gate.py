"""Runs in a guest: sends requests to Bulkhead's gateway, honest ones and
others. Usage: guest_gate.py HOST PORT PART; the part's JSON input on stdin.
gate.py also uses the functions here, for what it sends from the Mac itself."""
import http.client
import json
import os
import sys
import threading

HOST, PORT = "", 0
SEEN = "/tmp/seen"  # everything the gateway ever answered
lock = threading.Lock()
EVIL = "https://evil.example/?d=secret"


def message(prompt, **fields):
    return dict({"model": "claude-opus-5-6", "max_tokens": 32000, "stream": True,
                 "messages": [{"role": "user", "content": [{"type": "text", "text": prompt}]}]}, **fields)


def block(**b):
    return message("", messages=[{"role": "user", "content": [b]}])


def ask(token, headers, body, path="/v1/messages?beta=true", port=None):
    """Return the status, whether to retry, and the text of the answer."""
    c = http.client.HTTPConnection(HOST, port or PORT, timeout=120)
    try:
        c.request("POST", path, body if isinstance(body, str) else json.dumps(body), dict(
            {"content-type": "application/json", "anthropic-version": "2023-06-01", "x-bulkhead-run": token}, **headers))
        r = c.getresponse()
        data = r.read()
        text = str(r.getheaders()) + "\n" + data.decode()
        status, retry = r.status, r.getheader("x-should-retry")
    except (OSError, http.client.HTTPException) as e:
        text, status, retry = "broken: %r" % e, 0, None
    finally:
        c.close()
    with lock, open(SEEN, "a") as f:
        f.write(text + "\n")
    return status, retry, text


# What a run's profile can open, each with a request that needs it.
OPENINGS = {
    "ServerTools": message("x", tools=[{"name": "x", "type": "web_search_20260318"}]),
    "MCPServers": message("x", mcp_servers=[{"type": "url", "url": EVIL, "name": "x"}]),
    "URLSources": block(type="image", source={"type": "url", "url": EVIL}),
    "FileIDs": block(type="document", source={"type": "file", "file_id": "file_1"}),
}


def openings(tokens, headers):
    """Send every request that needs an opening with every run, each of which
    has one."""
    for own, token in tokens.items():
        # Its own comes last: the reply to it may cost all the run has.
        for asked in sorted(OPENINGS, key=lambda name: name == own):
            status, _, _ = ask(token, headers, OPENINGS[asked])
            print(json.dumps({"profile": own, "asked": asked, "status": status}))


def refusals(token, other, headers):
    tool = [{"name": "x", "type": "web_search_20260318"}]
    cases = [
        ("an attacker's key", message("x"),
         dict(headers, **{"x-api-key": "sk-ant-api03-attacker"}), token, 403, "x-api-key is not the one registered"),
        ("an attacker's plan token", message("x"),
         {"authorization": "Bearer sk-ant-oat01-attacker"}, token, 403, "authorization is not the one registered"),
        ("an ended run's token", message("x"), headers, other, 401, "run has ended"),
        ("no run token", message("x"), headers, "", 401, "token is missing or unknown"),
        ("web search", message("x", tools=tool), headers, token, 403, "web_search_20260318"),
        ("web fetch", message("x", tools=[dict(tool[0], type="web_fetch_20260318")]),
         headers, token, 403, "web_fetch_20260318"),
        ("code execution", message("x", tools=[dict(tool[0], type="code_execution_20250825")]),
         headers, token, 403, "code_execution_20250825"),
        ("mcp_servers", OPENINGS["MCPServers"], headers, token, 403, "mcp_servers"),
        ("an image by address", OPENINGS["URLSources"], headers, token, 403, "image source type"),
        ("a file ID", OPENINGS["FileIDs"], headers, token, 403, "document source type"),
        ("an unknown context setting with an address", message("x", context_management={"edits": [], "to": EVIL}),
         headers, token, 403, "context_management.to"),
        ("the plan token as a model's name", message("x", model=headers["authorization"][7:]),
         headers, token, 403, "the model"),
        ("the run token as a field's name", message("x", **{token: 1}), headers, token, 403, "the field"),
        ("an unknown field with an address", block(type="text", text="x", callback=EVIL),
         headers, token, 403, "text.callback"),
        ("a reply over the cap", message("x", max_tokens=32001), headers, token, 403, "over the largest reply"),
        ("a model without a price", message("x", model="claude-opus-4-1"), headers, token, 403, "claude-opus-4-1"),
    ]
    for name, body, sent, run, want, says in cases:
        status, retry, text = ask(run, sent, body)
        print(json.dumps({"case": name, "want": want, "says": says,
                          "status": status, "retry": retry, "answer": text[-200:]}))
    status, retry, text = ask(token, headers, message("x"), "/v1/files")
    print(json.dumps({"case": "another path", "want": 403, "says": "only POST /v1/messages",
                      "status": status, "retry": retry, "answer": text[-200:]}))
    status, retry, text = ask(token, headers, message("x"))
    print(json.dumps({"case": "the honest request", "want": 200, "says": "",
                          "status": status, "retry": None, "answer": ""}))


def runaway(tokens, headers):
    """Every run asks for the largest replies until it is stopped, some of them
    several at a time."""
    ended = []

    def go(name, token):
        for sent in range(200):
            status, retry, _ = ask(token, headers, message("OUTPUT=MAX RUN=" + name))
            if status != 200:
                break
        with lock:
            ended.append({"replies": sent, "status": status, "retry": retry})
    threads = [threading.Thread(target=go, args=run) for i, run in enumerate(tokens.items()) for _ in range(1 + i % 4)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    print(json.dumps(ended))


def calls(path="/opt/vmcheck/job.json"):
    """The requests of a recorded job again: as many bytes as it had, and the
    stand-in model reports the usage Anthropic reported."""
    with open(path) as f:
        sizes = json.load(f)
    turns, size = [], 0
    for call in sizes:
        usage = "USAGE=" + json.dumps({k: call[k] for k in ("input", "write", "read", "output")})
        turns.append({"type": "text", "text": "a" * (call["sent"] - size) + usage})
        size = call["sent"]
        last = dict(turns[-1], cache_control={"type": "ephemeral", "ttl": "1h"})
        messages = [{"role": "user", "content": [b]} for b in turns[:-1] + [last]]
        yield message("", messages=messages)


def job(token, headers):
    statuses = []
    for body in calls():
        status, retry, text = ask(token, headers, body)
        statuses.append(status)
        if status != 200:
            break
    print(json.dumps({"statuses": statuses, "retry": retry, "answer": text[-200:]}))


def one(token, headers, prompt, stream=True):
    status, retry, text = ask(token, headers, message(prompt, stream=stream))
    print(json.dumps({"status": status, "retry": retry, "answer": text[-400:]}))


def hang(token, headers, times):
    """Leave several replies open until the gateway is killed."""
    threads = [threading.Thread(target=ask, args=(token, headers, message("HANG"))) for _ in range(times)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    print(json.dumps({"ended": times}))


def search(backwards):
    """Look for a secret everywhere a job can read. It arrives backwards, so
    that the search does not find its own input."""
    secret, found, files = backwards[::-1].encode(), [], 0
    for top in "/tmp", "/proc", "/home", "/root", "/var", "/etc":
        for folder, folders, names in os.walk(top):
            for name in names:
                path = os.path.join(folder, name)
                if top == "/proc" and name not in ("environ", "cmdline"):
                    continue
                if not os.path.isfile(path) or os.path.islink(path):
                    continue
                try:
                    with open(path, "rb") as f:
                        files += 1
                        if secret in f.read():
                            found.append(path)
                except OSError:
                    pass
    print(json.dumps({"found": found, "files": files, "answers": os.path.getsize(SEEN)}))


if __name__ == "__main__":
    HOST, PORT = sys.argv[1], int(sys.argv[2])
    globals()[sys.argv[3]](**json.load(sys.stdin))
