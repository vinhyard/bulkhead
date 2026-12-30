# Bulkhead

Bulkhead runs a coding agent in its own small, throwaway Linux VM on a Mac. The
agent can reach only what its run allows, and only a patch comes back out. It is
one Go program: a daemon that owns the runs, and a command line that talks to it.

One run at a time works: a goal goes in, a patch comes back, and you can list, watch,
stop and resume runs. During a run the agent can ask you something, or ask for one more
website.

## Run something

It needs a Mac with Apple silicon, about 10 GB of free disk and
`brew install e2fsprogs go`. Replace `~/code/project` with the path to your Git
project.

```sh
go build -o bulkhead ./cmd/bulkhead
./bulkhead daemon -pay plan                       # leave it running; see "Paying with a Claude plan"
./bulkhead run ~/code/project "Fix a broken test" # in another terminal
./bulkhead asks                                   # what the run wants from you, if anything
./bulkhead review RUN                             # RUN is the name that run printed
./bulkhead proof RUN                              # what it still needs before it lands
./bulkhead land RUN
```

The first time, the daemon downloads OpenShell and the run builds the guest image,
which takes a few minutes. `run` ends with status 0 only if the run ended as it should.
Interrupting it stops the run, as `kill` does.

| Setting of `run` | Without it |
| --- | --- |
| `-dollars` | 2 |
| `-steps`, the requests to the model | 200 |
| `-minutes` | 60 |
| `-proof ci,mac` | what Claude Code says; see "Proof" |
| `-model` | `claude-opus-5-6` |
| `-commit` | `HEAD` |
| `-profile` | `sealed`; see "What a run may reach" |
| `-allow` | nothing approved |

Every command takes `-state FOLDER`, the folder for records, logs and downloads. It
is `~/.bulkhead` otherwise.

## What a run may reach

Each run has a profile. Whatever it does not name is refused.

| Profile | The model | Reading websites | Acting on websites |
| --- | --- | --- | --- |
| `sealed` | yes | no | no |
| `fetch` | yes | those on the allowlist | no |
| `attended` | yes | those, and each you approve for the run | only what you approve for the run |

```sh
./bulkhead run -profile fetch ~/code/project "Move to the newest version of the parser"
./bulkhead run -profile attended -allow "POST api.example.com/v1/issues" ~/code/project "..."
./bulkhead profile RUN sealed     # change a run that is going on
```

**Reading** is a GET or HEAD request without a body, over HTTPS on port 443.
**Acting** is a POST, PUT, PATCH or DELETE on one exact path. Approving an action also
lets the run read that site. An approval ends with its run, and no profile allows
everything.

**Three things together make an attack**: words from strangers, such as a web page;
data of yours, which every run holds; and a way to act outside. Bulkhead refuses to
start a run with all three unless it is `attended`, where you approved each act.

**A run may give up reach, but not gain any by itself.** The guest can ask the gateway
for a narrower profile. Only you widen one, on the Mac: with `bulkhead approve` when the
guest asks for one more website, or with `bulkhead profile`, which replaces what was
approved before. A sealed run that gets one website is `attended` from then on, but does
not read the allowlist.

**The allowlist** is the file `allowlist` in the state folder, one name on each line,
at most 32 with what you approve. Without it, `fetch` reads the Python, npm and Rust
package registries, the Python manual and MDN. Go's module proxy is not among them: it
asks other sites for a module on behalf of whoever names one, which carries words out.
A subdomain is a name of its own. A run keeps the list it started with: a change of the
file counts for the next run, or once you use `bulkhead profile` or `bulkhead resume` on
this one.

**The wall is outside the guest.** OpenShell opens each connection on the Mac and
refuses what the rules do not allow. It then asks Bulkhead about the rest, which
refuses a GET with a body and logs the request before it leaves. If Bulkhead does not
answer, or cannot log it, the request does not go out. A site whose TLS cannot be
opened, such as one that pins its certificate, cannot be used.

What this does not promise:

- **A run on `fetch` or `attended` can still carry a little data out.** The address
  and headers of a GET can hold words, and an allowed site sees them. With a plan's
  token in the guest, that can be the token. The log shows addresses, not headers. Use `sealed`
  when nothing may leave.
- An allowed site can hold a stranger's words, and a package can hold hostile code.
  Either may take the guest over. What it can then do is what the profile allows.
- An approved action may send anything you approved it for, including your project.

## Watch, stop and resume runs

| Command | Does |
| --- | --- |
| `bulkhead ps` | lists the live runs and the 20 newest that are over; `-all` lists all |
| `bulkhead top` | shows the live runs, what the working one does and the day's spending, every two seconds |
| `bulkhead log RUN` | shows what the run did, the web requests it made and what each model request cost |
| `bulkhead kill RUN` | stops a run at work; ends a stopped one for good |
| `bulkhead resume RUN` | has a stopped run go on; `-dollars`, `-steps` and `-minutes` set new limits |

| State | Means | Next |
| --- | --- | --- |
| running | its guest works | |
| waiting | its guest waits for you, and its minutes stand still | `asks` |
| stopped | it reached a limit or you stopped it; its guest is shut down | `resume` within 24 hours |
| interrupted | the daemon or the guest ended during the run; its guest is gone | `run` it again |
| done | it is over and its guest is gone | `review`, `proof`, `land` |
| landed | its patch is on a branch of the project | |

**A stopped run keeps its guest for 24 hours**, also while no daemon runs. `resume`
starts that guest again, and Claude Code goes on with the same conversation in the same
files. What was finished is not done or charged again, but the model reads the
conversation so far again, as with every request. A run that stopped at its own dollars,
steps or minutes needs a higher limit first. Limits count from the run's first start, so
a run that spent $2 of $2 goes on with `-dollars 4` and can spend $2 more. It keeps its
profile and what you approved. After 24 hours the guest is deleted, and what the run did until it stopped stays as its patch.

**A crash ends a run.** If the daemon or the guest dies while a run is at work, nobody
knows what state its files are in. The next daemon marks the run interrupted and deletes
its guest. Its log stays.

## What a guest may ask of you

Claude Code in a guest has four tools of Bulkhead's, at the gateway's address:

| Tool | Does |
| --- | --- |
| `ask_user` | asks you a question and waits for the answer |
| `request_egress` | asks for one more website, or one action there, and waits for your decision |
| `submit_result` | hands in the work: Bulkhead takes the patch out, checks it and says what is in it |
| `propose_memory` | proposes a note for whoever works on the project next |

| Command | Does |
| --- | --- |
| `bulkhead asks` | shows what waits for you |
| `bulkhead approve ID` | allows one request |
| `bulkhead deny ID` | refuses it, for the whole run; leaves a question unanswered |
| `bulkhead answer ID "TEXT"` | answers a question |
| `bulkhead notes RUN` | shows the notes a run proposes |
| `bulkhead land-notes RUN` | puts them on the new branch `bulkhead-notes/RUN` of the project |

A request looks like this, in `asks` and in the terminal of the run:

```
run 7k2mqx4d5a wants to read https://docs.example.com
Until this run is over, an approval lets out:
  reading anything at https://docs.example.com
Even a request that only reads can carry your project's data in its address.
The guest gives this reason:
| I need the manual of the parser.
Allow it with: bulkhead approve hq3v7xka
Refuse it with: bulkhead deny hq3v7xka
```

**Bulkhead draws it, not the guest.** What an approval opens, and which files a result
holds, is what the Mac worked out. The guest's own words stand below, and **each line of
them starts with `|`**, also in `run` and `log`. Whatever could move the cursor or hide
is spelled out, and such a line is at most 62 columns wide, or 79 with the date in `log`,
since a terminal that broke it would show the rest without its mark. So believe no
"approve" behind a `|`.

**An approval is for one request of one run.** It opens the website it names and nothing
else, and ends with the run; a stopped run that goes on still has it. There is no command
that approves all. Asking again for what you refused brings no second request. A run may
ask you 20 times between its start and its stop, with 4 requests waiting at once. One that
you leave waiting for 24 hours is over, and the guest goes on without.

**A tool whose definition changes is closed until you approve it.** What Claude Code reads
about a tool steers it, so the state folder keeps the SHA-256 of each definition. After an
update that changes one, no guest gets that tool, and `asks` shows the old and the new
text. The first daemon with a new state folder takes the definitions it comes with.

**A note changes nothing until you land it.** It is a file in `.bulkhead/notes`, in a patch
apart from the run's own, and a run that starts from a commit with it reads it. A note
steers every later run on the project, so read it as you read a patch.

What this does not promise:

- A guest can lie to you. Its reason for a website may be made up, and a website you
  approve gets whatever the guest puts into an address.
- Whoever runs programs as you on the Mac can approve too: the commands ask for no
  password.

## What OpenShell does, and what Bulkhead does

A guest is one VM. An engine creates guests and holds them in. The engine is
[OpenShell](https://github.com/ai-openshell/openshell), pinned to **0.1.12**.

| Job | Who does it |
| --- | --- |
| The VM | OpenShell |
| The web allowlist, default deny | OpenShell |
| Opening TLS to check a request's method | OpenShell |
| The connection log | OpenShell; Bulkhead copies its refusals into its own log |
| Which websites and requests a run may have | Bulkhead, in rules that OpenShell enforces |
| The model gateway: run tokens, spending limits, log of prompts and replies | Bulkhead |
| Copying a project in and bringing only a patch out | Bulkhead |
| Runs, approvals and the guest's tools | Bulkhead |

**Bulkhead builds none of OpenShell's four.** If one of them falls short, the fix
is a setting, a fix upstream or another engine, not a second copy here.

### Why this version and one guest at a time

0.1.12 is the version that was measured, on an M2 Pro with 16 GB. It is also the
last release with a VM driver for macOS, so moving off it means measuring again.

- A sealed guest reached nothing but the gateway port, in 35 tries, twice.
- A new guest made its first request in 8.5 seconds in the middle case; 2 of 10
  took over 10.
- One guest building for ten minutes made swap grow by nothing, two by 354 MB.
  Memory pressure rose with one guest, but also with none.

Bulkhead runs **one guest at a time**.

The measurement also shaped the engine interface:

| Measured on OpenShell 0.1.12 | So the interface |
| --- | --- |
| Input to a command over 4 MiB is refused, with the same status 1 a failing command gives | refuses it with an error of its own; projects go in with `CopyIn` |
| Guest names over about 19 characters fail | refuses them before anything starts |
| A stopped guest keeps its files only if its first process still ran | asks for a first process that lasts |
| In audit mode, its default, a denied request went through | has no way to ask for audit mode |
| Guests reach the Mac by names OpenShell makes up, three of them | has the engine say which one to use, and refuses names known to mean the Mac |

## What a guest is

A guest runs a pinned Debian with the usual build tools, Python, Git and a pinned
Claude Code, as a user that is not root. It has no folder of the Mac, no SSH agent
and none of your settings. It is deleted when its run is over; only a stopped run keeps
its guest for a while, shut down. If the daemon is killed, a guest at work dies with it,
and the next daemon deletes what is left.

Before anything of yours goes in, Bulkhead checks each guest:

- OpenShell must run it with its `vm` driver, and every endpoint must be on `enforce`.
- From inside, the guest must reach the gateway. It must reach no other port of the
  Mac and no name server on the internet.
- With an engine that gives guests a network interface, the Mac must not forward
  traffic between its networks. Bulkhead looks again every second and ends the guest
  if that changes. OpenShell gives none.

A guest that goes on after a stop is checked again. It holds your project by then, and
what it says about itself counts for less, but the Mac still sees a connection to
another port.

A website that a run is allowed by name must have a public address. A name that
leads to the Mac, your network or another private address does not resolve in the
guest. Bulkhead reads the Mac's own networks when it sets a guest's limits, so a
network the Mac joins later counts only from the next guest on.

### A project's own tools

Most guests cannot download anything, so a project lists the tools its checks need in
`.bulkhead/tools.json`, and commits that file:

```json
{"tools": [
  {"name": "jq", "url": "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-arm64",
   "sha256": "4dd2d8a0661df0b22f1bb9a1f9830f06b6f3b8f7d91211a1ef5d7c4f06a8b4a5"},
  {"name": "ninja", "url": "https://github.com/ninja-build/ninja/releases/download/v1.12.1/ninja-linux-aarch64.zip",
   "sha256": "5c25c6570b0155e95fce5918cb95f1ad9870df5768653afe128db822301a05a1", "bin": ["ninja"]}
]}
```

Each is a program for Linux on arm64, or a `.zip` or `.tar` archive whose programs
`bin` names. The Mac downloads them from public addresses only, checks their
SHA-256 and unpacks them in the guest. A run uses the list of the commit it starts
from, and `review` shows a changed list among the first things.

## Paying with a Claude plan

**This way is for your own use only**, with your own plan. Make a token that lasts up
to a year, and put it in your macOS Keychain. The second command asks for the token,
so it appears in no command line:

```sh
claude setup-token
security add-generic-password -U -a "$USER" -s bulkhead-claude-token -T "" -w
```

`-T ""` trusts no program, so macOS asks you each time the daemon starts and reads
it. Choose Allow, not Always Allow. The daemon keeps it in memory; it goes in no
file, and not in OpenShell's credential store.

**The token is inside the guest during a run**, because Claude Code signs in with it.
Know what that means:

- A guest that was taken over, by a hostile file in the project for example, can read
  it. A sealed guest reaches no address to send it to. One on `fetch` or `attended` could
  put it in a request to an allowed site. Bulkhead refuses a patch or removes text that
  holds it.
- It can still get out in a form nobody recognizes, such as base64 in a patch you
  merge and publish. Read the review.
- Whoever has the token can use your plan's allowance from any computer until it ends.
  Bulkhead's limits and log do not reach that use.
- It cannot read your Claude chats or connectors.

To revoke it, open claude.ai, Settings, Account, "Where you're logged in", and log out
that entry; if it is not there, remove it under Settings, Claude Code. Logging out of
all devices ends these tokens too. Then check that the old token fails before you
trust that it is gone, and delete the Keychain item.

With an API key instead, no real credential enters the guest:
`bulkhead daemon -pay key` reads the key from standard input.

## What goes in, and what comes out

**In:** a fresh clone of the project at one commit, with that commit's history.
It has no other branch, no remote, and none of the project's settings or hooks.
Uncommitted work stays on the Mac. A Git worktree works like any other copy.
Files kept by Git LFS arrive as their pointers.

**Out:** one patch, and the notes it proposes. The guest wrote the patch, so Bulkhead
treats it as hostile. Git never reads it: Bulkhead parses it, applies it to the files the
run started from, and checks each result against the ID the patch gives. It refuses a
patch that

- is over 16 MB, changes over 2,000 files, or unpacks to over 64 MB
- names a path over 1,024 bytes or 64 folders deep, or too many names in all
- names a path outside the project, or one inside `.git` in any spelling a Mac
  takes for it
- adds or changes a link that leads out of the project or into `.git`
- adds or changes a submodule
- changes which filters, diff drivers or merge drivers `.gitattributes` names
- has names a Mac cannot tell apart
- holds the run's token or the plan's

A patch that takes over five minutes to bring out and check is given up.

| Command | Does |
| --- | --- |
| `bulkhead proof RUN` | says what the patch still needs, and puts it on the branch `bulkhead-proof/RUN` for those checks |
| `bulkhead review RUN` | shows the patch; hooks, CI, scripts, build files, Git settings and links come first |
| `bulkhead land RUN` | puts it on the new branch `bulkhead/RUN`, one commit after the one the run started from |

Until `proof` or `land`, nothing of a run is in the project. Both change no working copy
and run no hook; merging the branch is up to you. **Code you merge runs like any
other**, and these checks do not judge what it does, so read the review.

### Proof

A guest cannot run everything a patch needs. So each patch says what is still to be
shown, and `land` refuses it until all of that has passed:

| Proof | Is |
| --- | --- |
| `ci` | the project's own hosted checks |
| `mac` | a build or a check on a real Mac |
| `studio` | a check done by hand in an app the guest cannot run, such as a game editor |

Claude Code names them when it hands in its work, or else at the end of what it says last.
If it does neither, the patch needs `ci`. A guest could leave out what it should name, so
`run -proof` sets what a patch needs whatever the guest says. Include `studio` in
`run -proof` when a manual app check must pass before the patch can land.

Bulkhead cannot see these checks. Whoever makes one, a person or an agent on the Mac,
takes the branch `bulkhead-proof/RUN` and then says what came of it:

```sh
bulkhead proof RUN ci passed
bulkhead proof RUN mac passed
bulkhead proof RUN studio passed
bulkhead proof RUN ci failed < output.txt
```

The last one starts a new run. Its guest starts from the failed patch, and Claude Code
gets the first goal and the last 32 KB of the output. The new run has the first one's
limits, and its patch needs all the proof the first one did, because it holds both
changes. It is `sealed`, whatever the first one could reach. **Read the review before
you give a patch to hosted checks**: they run its code.

## The model gateway

The gateway is the one address every guest can reach: a proxy on the Mac between
Claude Code and the model. Every engine uses the same one. OpenShell's own request
filter is not enough, because it never sees credential headers and cannot send
Bulkhead's refusal.

**It refuses by default.** Only `POST /v1/messages` passes on to the model, for the models in
`internal/gateway/price.go`, with replies up to 32,000 tokens. The model can itself
carry data out, so the gateway also refuses tools that run on Anthropic's side, MCP
servers, images and documents named by address, file IDs, unknown fields that could
hold an address, and any credential but the registered one. No network profile opens any
of them yet. Text for the model may hold addresses.

**It knows each run by a secret token**, which it strips. Tokens are kept in memory
only, so after a restart every old one is refused.

Bulkhead sets these in the guest:

| Variable | With a plan login | With an API key |
| --- | --- | --- |
| `ANTHROPIC_BASE_URL` | the gateway | the gateway |
| `ANTHROPIC_CUSTOM_HEADERS` | `x-bulkhead-run: <run token>` | the same |
| `BULKHEAD_RUN`, for the guest's tools | the run token | the same |
| `CLAUDE_CODE_MAX_OUTPUT_TOKENS` | `32000` | `32000` |
| The credential | `CLAUDE_CODE_OAUTH_TOKEN`: the login token | `ANTHROPIC_API_KEY`: the run token |

An API key stays on the Mac: the gateway puts it in place of the run token. A plan's
login token has to be in the guest, and dollars are then estimates at list price,
because no bill confirms them.

**It stops a run** at its dollars, steps or minutes, by default $2, 200 and 60, and
all runs at $20 a day. The time a guest waits for you does not count. Before a request
goes out, the gateway sets aside the most it can cost; afterwards it charges what the
model reported. Requests in parallel count together. Near a limit, and for a request with a PDF, it asks Anthropic's free token
counter for the exact size, which adds one round trip. Near a limit it also shortens
the reply, to no less than 4,096 tokens. Then it answers 429 with
`x-should-retry: false`, which ends Claude Code at once. The run is then stopped: what it
did so far comes back as its patch, and its guest is kept for 24 hours.

A request that fails for another reason, such as no connection to the model, gets a
502 that Claude Code may retry. A run may have 12 requests open at once.

What the limit does not promise:

- The gateway counts on the part of a conversation it just saw enter the model's
  cache, for one request at a time. If that cache is lost early, one request can pass
  a run's limit, in the longest measured job by up to about $1.80. After that the run
  is priced as if there were no cache. The day's limit can be passed the same way,
  once by each run. Without counting on the cache, long jobs stopped at about half
  their limit.
- A reply that is under way is not cut off when the minutes run out.

**It logs every request and reply**, what guests do on the web, and what they ask of you
with what you decide, under the state folder, with credentials and run
tokens removed. Each line holds the hash of the line before, so a changed, moved or
missing line shows. Lines cut from the end show only against a copy of the last hash,
which `bulkhead verify-log` prints. The log survives the program being killed, but its last
lines may not survive a power cut. A request that was open then is charged in full.
Credentials are also removed from names a guest chose, such as a model's or a
field's. One that a guest writes in another form, such as base64, is not recognized.

For the web, each allowed or refused request is a line with its host, method and path:

- An allowed request is logged with its query before it leaves, or it does not leave.
- A refusal is copied from OpenShell's logs, a moment later. A connection that was
  refused has no method or path, because none was sent. For a few malformed requests,
  such as one that names another site inside, OpenShell gives no path. For UDP and
  ping it does not say where they were headed.
- **A guest that floods the network can keep some refusals out of the log.** OpenShell
  drops lines when it has over 1,024 waiting, and no setting changes that. In a
  check, 40 programs made requests at the same time. Of 400 requests the log had each
  refusal; of 1,600 it missed 9, and 11 the next time. They were refused all the same,
  and an allowed request is never missing.
- After 10,000 of these lines the run is stopped, so that no guest fills the disk. Its
  patch is kept, unless the guest still makes requests while Bulkhead collects it, and
  `resume` gives it 10,000 more.
- A change of profile is a line too, with who asked for it.

## Layout

| Folder | Holds |
| --- | --- |
| `cmd/bulkhead` | the program, and the one list of engines |
| `internal/cli` | the command line |
| `internal/daemon` | the long-running half, and the socket the command line uses |
| `internal/run` | one run from start to end: the wall check, Claude Code, stop and resume, the clean-up |
| `internal/image` | the guest image |
| `internal/tools` | a project's own tools |
| `internal/engine` | the engine interface and the rules every engine keeps |
| `internal/engine/enginetest` | the checks every engine must pass |
| `internal/engine/standin` | an engine with no VM, for tests |
| `internal/engine/openshell` | the OpenShell engine, its pinned version and checksums |
| `internal/public` | which addresses are on the public internet |
| `internal/fetch` | downloads that are pinned by their SHA-256 |
| `internal/ledger` | the run records, in SQLite |
| `internal/workspace` | the clone that goes in, the patch that comes out, review and land |
| `internal/gateway` | the model gateway: checks, prices, limits and log |
| `internal/gateway/modeltest` | a stand-in model, for tests and the VM checks |
| `internal/workspace/workspacetest` | Git for tests, and for a stand-in guest |
| `internal/policy` | the three profiles, and the limits each stands for |
| `internal/broker` | the guest's four tools, their pinned definitions, and the requests that wait for you |
| `vmcheck` | checks on real VMs, run by hand |

### Adding an engine

1. Write a package that implements `engine.Engine`.
2. In its test, call `enginetest.Check`.
3. Add one line to the list in `cmd/bulkhead/main.go`.

Nothing that uses an engine changes. Before anyone relies on the engine's wall,
measure it as `vmcheck` measures OpenShell's.

## Checks

GitHub runs `scripts/check.sh` on Linux and on a Mac, for every pull request and
for `main`. A pull request from somebody outside the project waits until the owner
lets it run.

| Check | Where |
| --- | --- |
| `scripts/check.sh`: format, modules, build and vet | GitHub, or by hand anywhere |
| The tests, also in `scripts/check.sh` | GitHub, or by hand on Linux |
| [VM checks](vmcheck/README.md) | by hand, on a Mac with Apple silicon |

On a person's Mac `scripts/check.sh` leaves the tests out and says so.
