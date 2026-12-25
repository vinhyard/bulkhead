# Bulkhead

Bulkhead runs a coding agent in its own small, throwaway Linux VM on a Mac. The
agent can reach only what its run allows, and only a patch comes back out. It is
one Go program: a daemon that owns the runs, and a command line that talks to it.

It is not usable yet. So far the repository holds the engine interface, a
stand-in engine, the run records, the way in and out for a project, and the
checks. `bulkhead run` does not exist, so nothing makes a run to review yet.

## What OpenShell does, and what Bulkhead does

A guest is one VM. An engine creates guests and holds them in. The engine is
[OpenShell](https://github.com/ai-openshell/openshell), pinned to **0.1.12**.

| Job | Who does it |
| --- | --- |
| The VM | OpenShell |
| The web allowlist, default deny | OpenShell |
| Opening TLS to check a request's method | OpenShell |
| The connection log | OpenShell |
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

## What goes in, and what comes out

**In:** a fresh clone of the project at one commit, with that commit's history.
It has no other branch, no remote, and none of the project's settings or hooks.
Uncommitted work stays on the Mac. A Git worktree works like any other copy.
Files kept by Git LFS arrive as their pointers.

**Out:** one patch. The guest wrote it, so Bulkhead treats it as hostile. Git
never reads it: Bulkhead parses it, applies it to the files the run started from,
and checks each result against the ID the patch gives. It refuses a patch that

- is over 16 MB, changes over 2,000 files, or unpacks to over 64 MB
- names a path over 1,024 bytes or 64 folders deep, or too many names in all
- names a path outside the project, or one inside `.git` in any spelling a Mac
  takes for it
- adds or changes a link that leads out of the project or into `.git`
- adds or changes a submodule
- changes which filters, diff drivers or merge drivers `.gitattributes` names
- has names a Mac cannot tell apart

| Command | Does |
| --- | --- |
| `bulkhead review -state FOLDER RUN` | shows the patch; hooks, CI, scripts, build files, Git settings and links come first |
| `bulkhead land -state FOLDER RUN` | puts it on the new branch `bulkhead/RUN`, one commit after the one the run started from |

Until `land`, nothing of a run is in the project. `land` changes no working copy
and runs no hook; merging the branch is up to you. **Code you merge runs like any
other**, and these checks do not judge what it does, so read the review.

## Layout

| Folder | Holds |
| --- | --- |
| `cmd/bulkhead` | the program, and the one list of engines |
| `internal/cli` | the command line |
| `internal/daemon` | the long-running half |
| `internal/engine` | the engine interface and the rules every engine keeps |
| `internal/engine/enginetest` | the checks every engine must pass |
| `internal/engine/standin` | an engine with no VM, for tests |
| `internal/engine/openshell` | the pinned version and its checksums; the engine comes later |
| `internal/ledger` | the run records, in SQLite |
| `internal/workspace` | the clone that goes in, the patch that comes out, review and land |
| `internal/gateway`, `policy`, `broker` | what each will do; no code yet |
| `vmcheck` | checks on real VMs, run by hand |

### Adding an engine

1. Write a package that implements `engine.Engine`.
2. In its test, call `enginetest.Check`.
3. Add one line to the list in `cmd/bulkhead/main.go`.

Nothing that uses an engine changes. Before anyone relies on the engine's wall,
measure it as `vmcheck` measures OpenShell's.

## Checks

The project has no hosted checks. People run these by hand:

| Check | Where |
| --- | --- |
| `scripts/check.sh`: format, modules, build and vet | anywhere |
| The tests, also in `scripts/check.sh` | anywhere but a Mac |
| [VM checks](vmcheck/README.md) | the owner's Mac |

On a Mac `scripts/check.sh` leaves the tests out and says so.
