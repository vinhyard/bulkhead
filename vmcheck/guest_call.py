"""Runs in a guest: call one of Bulkhead's tools without Claude Code, as any program
there can, and print the answer. Without arguments it lists the tools instead.
Usage: guest_call.py [TOOL ARGUMENTS]"""
import json
import os
import sys
import urllib.error
import urllib.request

VERSION = "2026-07-28"
method = "tools/call" if sys.argv[1:] else "tools/list"
params = {"_meta": {"io.modelcontextprotocol/protocolVersion": VERSION}}
name, _, token = os.environ["ANTHROPIC_CUSTOM_HEADERS"].partition(": ")
headers = {name: token, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
           "MCP-Protocol-Version": VERSION, "Mcp-Method": method}
if sys.argv[1:]:
    params.update(name=sys.argv[1], arguments=json.loads(sys.argv[2]))
    headers["Mcp-Name"] = sys.argv[1]
body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode()
try:
    with urllib.request.urlopen(urllib.request.Request(os.environ["ANTHROPIC_BASE_URL"] + "/bulkhead/tools", body, headers)) as r:
        said = r.read().decode()
except urllib.error.HTTPError as e:
    sys.exit("%d: %s" % (e.code, e.read().decode()))
result = json.loads(said if method == "tools/list" else said.partition("data: ")[2])["result"]
print("\n".join(t["name"] for t in result["tools"]) if method == "tools/list" else result["content"][0]["text"])
