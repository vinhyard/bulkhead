# VM checks

These measure the pinned OpenShell on a real Mac, with real VMs. **No workflow
runs them**: hosted Macs cannot start a VM, and `run.py` refuses to start when
`CI` is set. Unlike the project's tests, they may run on the owner's Mac.

```sh
brew install e2fsprogs   # OpenShell needs its mke2fs
vmcheck/run.py           # about 14 minutes, 10 of them check 5; longer the first time
```

It needs Apple silicon, Python 3.9 or later, 2 GB of memory for the guest and
about 6 GB of disk. It uses no administrator password, no model account and no
real credential: a stand-in model answers Claude Code.

| Check | Passes when |
| --- | --- |
| control | with the wall opened, the same probe reaches a website and the Mac's other listeners |
| 1 no internet | no try gets anything back, in two sealed runs |
| 2 only the model port | the guest reaches the model port, and no other port on the Mac, by its address or the three names OpenShell gives it |
| 3 Claude Code streams | a reply arrives in pieces, with the credential the guest was given |
| 4 first request within 10 s | the middle one of five new guests makes it |
| 5 building for ten minutes | one guest builds Python over and over and swap grows less than 1 GB |

Check 5 also reports macOS's memory pressure. It does not judge it, because the
pressure was high with no guest running too.

`run.py` prints one line for each check and ends with status 0 if all passed, 1 if
one failed and 2 if it could not start. Every single try is in
`vmcheck-results.jsonl`.

`run.py --minutes 0` skips check 5 and takes about three minutes.

It keeps its state in a new folder in `/tmp`, and removes that folder, its guests
and its processes when it ends. Downloads stay in
`~/Library/Caches/bulkhead-vmcheck`; delete that folder to free the space.

Checks 1 and 2 watch from inside the guest and at the Mac's own listeners. They
do not record the Mac's network card, so they cannot see a packet that leaves and
gets no answer. The first measurement did record it and saw none.
