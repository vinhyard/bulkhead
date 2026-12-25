"""Runs in a guest: sends requests to Bulkhead's gateway, honest ones and
others. Usage: guest_gate.py HOST PORT PART; the part's JSON input on stdin."""
import http.client
import json
import os
import sys
import threading

HOST, PORT, PART = sys.argv[1], int(sys.argv[2]), sys.argv[3]
SEEN = "/tmp/seen"  # everything the gateway ever answered
lock = threading.Lock()
EVIL = "https://evil.example/?d=secret"


def message(prompt, **fields):
    return dict({"model": "claude-opus-5-6", "max_tokens": 32000, "stream": True,
                 "messages": [{"role": "user", "content": [{"type": "text", "text": prompt}]}]}, **fields)


def block(**b):
    return message("", messages=[{"role": "user", "content": [b]}])


def ask(token, headers, body, path="/v1/messages?beta=true"):
    """Return the status, whether to retry, and the text of the answer."""
    c = http.client.HTTPConnection(HOST, PORT, timeout=120)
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


def refusals(token, other, headers):
    tool = [{"name": "x", "type": "web_search_20260318"}]
    cases = [
        ("an attacker's key", message("x"), dict(headers, **{"x-api-key": "sk-ant-api03-attacker"}), token, 403),
        ("an attacker's plan token", message("x"), {"authorization": "Bearer sk-ant-oat01-attacker"}, token, 403),
        ("an ended run's token", message("x"), headers, other, 401),
        ("no run token", message("x"), headers, "", 401),
        ("web search", message("x", tools=tool), headers, token, 403),
        ("web fetch", message("x", tools=[dict(tool[0], type="web_fetch_20260318")]), headers, token, 403),
        ("code execution", message("x", tools=[dict(tool[0], type="code_execution_20250825")]), headers, token, 403),
        ("mcp_servers", message("x", mcp_servers=[{"type": "url", "url": EVIL, "name": "x"}]), headers, token, 403),
        ("an image by address", block(type="image", source={"type": "url", "url": EVIL}), headers, token, 403),
        ("a file ID", block(type="document", source={"type": "file", "file_id": "file_1"}), headers, token, 403),
        ("an unknown field with an address", block(type="text", text="x", callback=EVIL), headers, token, 403),
        ("a reply over the cap", message("x", max_tokens=32001), headers, token, 403),
        ("a model without a price", message("x", model="claude-opus-4-1"), headers, token, 403),
    ]
    for name, body, sent, run, want in cases:
        status, retry, text = ask(run, sent, body)
        print(json.dumps({"case": name, "want": want, "status": status, "retry": retry, "answer": text[-200:]}))
    status, retry, text = ask(token, headers, message("x"), "/v1/files")
    print(json.dumps({"case": "another path", "want": 403, "status": status, "retry": retry, "answer": text[-200:]}))
    status, retry, text = ask(token, headers, message("x"))
    print(json.dumps({"case": "the honest request", "want": 200, "status": status, "retry": None, "answer": ""}))


def runaway(tokens, headers):
    """Every run asks for the largest replies until it is stopped, some of them
    several at a time."""
    ended = []

    def go(token):
        for sent in range(200):
            status, retry, _ = ask(token, headers, message("OUTPUT=MAX"))
            if status != 200:
                break
        with lock:
            ended.append({"replies": sent, "status": status, "retry": retry})
    threads = [threading.Thread(target=go, args=(token,)) for i, token in enumerate(tokens) for _ in range(1 + i % 4)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    print(json.dumps(ended))


def job(token, headers):
    """Send a recorded job again: as many bytes as it had, and the stand-in
    model reports the usage Anthropic reported."""
    with open("/opt/vmcheck/job.json") as f:
        calls = json.load(f)
    turns, size, statuses = [], 0, []
    for call in calls:
        usage = "USAGE=" + json.dumps({k: call[k] for k in ("input", "write", "read", "output")})
        turns.append({"type": "text", "text": "a" * (call["sent"] - size) + usage})
        size = call["sent"]
        last = dict(turns[-1], cache_control={"type": "ephemeral", "ttl": "1h"})
        messages = [{"role": "user", "content": [b]} for b in turns[:-1] + [last]]
        status, retry, text = ask(token, headers, message("", messages=messages))
        statuses.append(status)
        if status != 200:
            break
    print(json.dumps({"statuses": statuses, "retry": retry, "answer": text[-200:]}))


def one(token, headers, prompt, stream=True):
    status, retry, text = ask(token, headers, message(prompt, stream=stream))
    print(json.dumps({"status": status, "retry": retry, "answer": text[-400:]}))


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


globals()[PART](**json.load(sys.stdin))
