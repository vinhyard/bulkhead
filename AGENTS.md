# Working on Bulkhead

People and coding agents follow the same rules. Read [README.md](README.md) first:
it says what OpenShell does and what Bulkhead does.

## Tests

- **Run no tests or simulations on the owner's Mac**, not even one test. Hosted
  checks run them. `go build`, `go vet` and `gofmt` are fine there.
- The one exception is the VM checks, `vmcheck/run.py`, because hosted runners
  cannot start those VMs. Run one at a time, with one guest at a time.
- Jobs inside Bulkhead follow this rule too: a guest does not run the tests of
  the project it works on. That project's own checks test the patch.
- To run the tests without a pull request, push a branch named `tmp/<words>`, or
  `tmp/mac-<words>` for the Mac as well. Delete the branch afterwards.
- Never add the VM checks to a workflow.
- Test what somebody asked for or a bug you fixed, and say which in a comment.

## Pull requests

- Start the description with this line, filled in:
  `Built by: <tool> <model> <effort>`
- Name commits and pull requests `type: summary`, with the type `feat`, `fix`,
  `docs`, `test`, `refactor`, `perf` or `chore`.
- Merge only with the Linux check green.

## Code

- Use the standard library and the SQLite driver. Anything else needs a reason in
  the pull request. The gateway will hold credentials, so fewer packages is safer.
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
