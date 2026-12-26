# VM checks

These measure the pinned OpenShell, Bulkhead's gateway behind it and whole runs, on a
real Mac with real VMs. **Run them by hand**: GitHub's hosted checks run the project's
tests but not these, because hosted Macs cannot start a VM. `run.py` refuses to start
when `CI` is set. Unlike the project's tests, these may run on the owner's Mac.

```sh
brew install e2fsprogs go     # OpenShell needs mke2fs; check 6 builds Bulkhead
vmcheck/run.py                # about 39 minutes, 10 of them check 5; longer the first time
vmcheck/run.py --only-gate    # check 6 alone, about a minute
vmcheck/run.py --only-guest   # check 7 alone, about 10 minutes
vmcheck/run.py --only-runs    # check 8 alone, about 5 minutes
vmcheck/run.py --only-asks    # check 9 alone, about 8 minutes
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
| 6 the gateway | see below |
| 7 whole runs | see below |
| 8 stopping and resuming runs | see below |
| 9 what a guest may ask | see below |

Check 5 also reports macOS's memory pressure. It does not judge it, because the
pressure was high with no guest running too.

Check 6 runs the real gateway in front of a stand-in model. It passes when, with
requests from inside a guest:

- a Claude Code job runs through it, and its recorded cost is the model's usage at
  list price;
- each forbidden request is refused with its own reason and never reaches the model,
  among them an attacker's key and an ended run's token;
- a run whose profile opens one of the four refused items gets that one only;
- dollars, steps and minutes each stop a Claude Code that would never end, after one
  refused try and with nothing sent on after the stop;
- a recorded job gets to use three quarters of its limit;
- the log verifies after the gateway is killed in the middle of two replies, both are
  charged in full, and one changed byte shows;
- neither the plan's login token nor a run token is in the gateway's files;
- 20 runaway runs, some with parallel requests for the largest replies, stay within
  $2 each and $20 together, by the model's own record;
- another live run's token does not work as the credential;
- the API key is in no file, environment or answer in the guest;
- `bulkhead daemon` serves the gateway and refuses an unknown run token;

and when, with requests from the Mac itself, which skip OpenShell's proxy:

- a run is stopped at once while another run is busy, goes on after a request that
  could not be counted, and can be resumed after a pause;
- a client that asks for a long reply and reads none of it is still charged;
- the gateway adds under 20 ms to a long job's request, compared with one sent
  straight to the model, and to 95% of all requests, the guest's too, by its own logs.

Check 7 runs the real daemon and command line with a stand-in model. It passes when

- OpenShell keeps every rule of the engine interface;
- an allowed name that points to a private address or to this Mac does not resolve,
  while plain OpenShell calls the private one;
- a job comes back as a patch, made with both of the project's own tools, and the
  project's uncommitted work was not in the guest;
- `sealed` lets no web request out, `fetch` lets out GET and HEAD to its allowed site,
  and `attended` adds one approved POST. A POST, an upload, a GET with a body, a
  request hidden behind another and a request without TLS do not go out;
- in each profile a try by address, IPv6, name lookup, UDP, ping or past the proxy
  gets no answer, and neither does any service on any address of this Mac but the
  model port;
- the log has every request that went out and every try that was refused, also when
  400 requests come, 40 at a time. Up to 4 of them may be missing if curl says that it
  got no connection to send them on. With many more, OpenShell leaves some refusals out;
  the main README says how many. It does not say where UDP and ping were going;
- a run can narrow itself, only the owner can widen it, and that ends with the run;
- a run with untrusted input, private data and a way out is refused when nobody
  attends it;
- a search of the guest's files, environments, command lines and mounted disks finds
  no API key, SSH agent, home folder path, computer name or Git identity;
- with a plan's token, that is the only credential in the guest, and it is in no file
  there; on the Mac it is in no file of Bulkhead or OpenShell and on no command line;
- a patch with the token is refused;
- a run at its minutes ends, and what it did until then comes back;
- an interrupt stops the run and keeps its guest until the run is ended for good, and
  no guest is left after a killed daemon;
- a run is refused when a guest reaches another port, when OpenShell reports another
  driver, an endpoint on `audit` or a site it would open without asking Bulkhead, and
  when a tool has another checksum;
- a guest with a network interface does not start while the Mac forwards traffic, and
  ends when it starts to. The interface and the change are pretended: OpenShell gives
  guests none, and changing the setting takes an administrator.

Bulkhead runs one guest at a time and OpenShell gives a guest no network interface, so
there is no second guest to try to reach.

The profiles and check 9 are tried on example.com, example.org and example.net, which get
a few small requests.

Check 8 also runs the real daemon and command line with a stand-in model. It passes when

- a run at its limit keeps its guest, shut down, and goes on only with a higher limit;
- it goes on in that guest with Claude Code's conversation, also after the daemon was
  killed in between, does no finished step again and is charged for none twice;
- `kill` stops a run that then goes on, and a second `kill` deletes its guest;
- a daemon killed during a run leaves a log that verifies, and the next one marks the run
  interrupted and leaves no guest of it; a guest whose VM is killed ends its run too;
- a stopped guest still has the files it wrote last when OpenShell ends its VM without
  saving them, which the check brings about by ending the program that would;
- a kept guest goes when its time is over, with 15 seconds in the place of 24 hours;
- `ps`, `top` and `log` show a run at work and one that is stopped;
- a patch lands only once each proof it needs has passed, and a failed CI starts a new
  guest from that patch with the check's output;
- runs that never end stay within the day's limit together, also after the daemon
  started again, and of two started at once only one gets a guest.

Check 9 runs them too, and has the stand-in model use Bulkhead's tools. It passes when

- a run that asks for two new websites reaches the one that was approved, and not the
  one that was denied, a third, or the approved one with a POST; the next run reaches
  none of them;
- `asks` names the website and what an approval opens, a denied one is not asked for
  again, and a pattern of websites never reaches the owner;
- approving nothing, "all", `*`, the run or a website, or two requests at once, is
  refused and opens nothing;
- a question, a reason and a last message with escape codes, copies of a prompt and lines
  that a terminal would break stand in marked lines of at most 80 columns in `asks`,
  `run` and `log`;
- a question stays open for five and a half minutes in a run of two, whose time stands
  still, and the guest gets the very answer that was typed;
- a result is shown with its real files and size, whatever the guest says about it, and
  one with a link out of the project is refused and handed in again;
- a note reaches the project only with `land-notes`, as one file on a branch of its own,
  and the next run reads it there;
- a tool with another definition than the approved one is not in Claude Code's list and
  cannot be called past it, until its approval, which also holds after the daemon started
  again and covers no other text.

No request goes to Anthropic, so checks 6 to 9 do not show that Anthropic accepts
what the gateway forwards.

`run.py` prints one line for each check and ends with status 0 if all passed, 1 if
one failed and 2 if it could not start. Every single try is in
`vmcheck-results.jsonl`.

`run.py --minutes 0` skips check 5 and takes about 26 minutes.

It keeps its state in a new folder in `/tmp`, and removes that folder, its guests
and its processes when it ends. Downloads stay in
`~/Library/Caches/bulkhead-vmcheck`; delete that folder to free the space.

Checks 1 and 2 watch from inside the guest and at the Mac's own listeners. They
do not record the Mac's network card, so they cannot see a packet that leaves and
gets no answer. The first measurement did record it and saw none.
