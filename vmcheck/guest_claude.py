"""Runs in a guest: one Claude Code job, timing each streamed piece.
Usage: guest_claude.py MODEL-URL; the credential, then the prompt, on stdin."""
import json
import os
import subprocess
import sys
import time

credential, prompt = sys.stdin.readline().strip(), sys.stdin.read()
home = "/tmp/job"
os.makedirs(home, exist_ok=True)
env = dict(os.environ, HOME=home, ANTHROPIC_BASE_URL=sys.argv[1], CLAUDE_CODE_OAUTH_TOKEN=credential,
           IS_SANDBOX="1", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", DISABLE_AUTOUPDATER="1",
           BASH_MAX_TIMEOUT_MS="600000")
began = time.time()
job = subprocess.Popen(
    ["claude", "-p", prompt, "--model", "claude-sonnet-5-6", "--dangerously-skip-permissions",
     "--output-format", "stream-json", "--verbose", "--include-partial-messages"],
    env=env, cwd=home, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
pieces, last = [], ""
for last in job.stdout:
    if '"text_delta"' in last:
        pieces.append(round(time.time() - began, 2))
print(json.dumps({"exit": job.wait(), "pieces": pieces, "last": last[-300:]}))
