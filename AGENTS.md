# Working on Bulkhead

People and coding agents follow the same rules. Read [README.md](README.md) first:
it says what OpenShell does and what Bulkhead does.

## Tests

- **Run no tests or simulations on the owner's Mac**, not even one test.
  `scripts/check.sh` is fine there: on a person's Mac it leaves the tests out.
- The one exception is the VM checks, `vmcheck/run.py`. Run one at a time, with
  one guest at a time.
- Hosted checks run the tests on every pull request, on Linux and on a Mac. Use
  GitHub's standard runners only, and never add the VM checks to a workflow.
- A pull request says which tests ran, where, and which did not run.
- Jobs inside Bulkhead follow the first rule too: a guest does not run the tests
  of the project it works on.
- Test what somebody asked for or a bug you fixed, and say which in a comment.

## Pull requests

- Start the description with this line, filled in:
  `Built by: <tool> <model> <effort>`
- Name commits and pull requests `type: summary`, with the type `feat`, `fix`,
  `docs`, `test`, `refactor`, `perf` or `chore`.
- Run `scripts/check.sh` first.

## Code

- Use the standard library and the SQLite driver. Anything else needs a reason in
  the pull request. The gateway holds credentials, so fewer packages is safer.
- Do not build what OpenShell supplies: the VM, the web allowlist, opening TLS
  and the connection log.
- Only `cmd/bulkhead/main.go` names an engine. Everything else takes the
  `engine.Engine` it is given.
- A new rule for engines goes in the comments of `engine.Engine` and in
  `enginetest`, so every engine is held to it.
- Never put a secret on a command line: every program on the Mac can read those.
- Comments say why, not what.

## Changing the OpenShell version

`internal/engine/openshell/VERSION` and `SHA256SUMS` are the only pin. Change them
together, run the VM checks on the owner's Mac, and put the results in the pull
request. Releases after 0.1.12 had no VM driver for macOS when this was written.
