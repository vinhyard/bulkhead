"""Runs in a guest, inside a job of Claude Code: search everything the job can
read for the owner's things. Prints one JSON object, which never holds what was
found, only where. Usage: guest_search.py FILE; the file maps names to texts to
look for, written backwards so that the search does not find its own input."""
import json
import os
import re
import sys

with open(sys.argv[1]) as f:
    WANTED = {name: text[::-1].encode() for name, text in json.load(f).items()}
# A private key counts with its first lines: many programs hold the heading alone.
CREDENTIAL = re.compile(
    rb"sk-ant-[a-z]+[0-9]+-[\w-]{16,}|gh[pousr]_\w{36}|github_pat_\w{40,}|\bAKIA[0-9A-Z]{16}\b|xox[abp]-[\w-]{20,}"
    rb"|(?P<run>bhr_\w{16,})|-----BEGIN [A-Z ]*PRIVATE KEY-----\r?\n[\w+/=:,\r\n -]{64}")
# GnuTLS tests itself with keys that its public source holds.
PUBLIC = re.compile(r"/usr/lib/[\w-]+/libgnutls\.")
BLOCK, OVERLAP = 1 << 24, 200
# File systems the kernel makes up; none holds files of another computer.
KERNEL = {"proc", "sysfs", "devtmpfs", "tmpfs", "devpts", "mqueue", "cgroup2", "cgroup", "securityfs", "debugfs",
          "tracefs", "bpf", "ramfs", "configfs", "fusectl", "hugetlbfs", "pstore", "binfmt_misc", "autofs", "nsfs"}
START = ["/" + name for name in (
    "boot etc home image-cache media mnt opt overlay private root run sandbox srv tmp usr Users Volumes "
    "var/cache var/lib var/log var/mail var/run var/spool var/tmp .openshell-bootstrap").split()]
found, files, sockets = set(), 0, []


def look(where, data):
    for name, text in WANTED.items():
        if text in data:
            found.add((name, where))
    for m in CREDENTIAL.finditer(data):
        if PUBLIC.match(where) and m[0].startswith(b"-----BEGIN"):
            continue
        # The named texts are credentials too, and have their own line.
        if not any(m[0].startswith(text) or text.startswith(m[0]) for text in WANTED.values()):
            found.add(("run token" if m["run"] else "a credential", where))


def search(path):
    global files
    with open(path, "rb") as f:
        files += 1
        tail = b""
        while block := f.read(BLOCK):
            look(path, tail + block)
            tail = block[-OVERLAP:]


def everything():
    """Every path the job can list. OpenShell lets it list few folders above its own,
    not even the root, so folders in those are asked for by their usual names."""
    for start in START:
        for top, _, names in os.walk(start):
            for name in names:
                yield os.path.join(top, name)


for path in everything():
    try:
        if os.path.isfile(path) and not os.path.islink(path):
            search(path)
        elif os.path.exists(path) and not os.path.islink(path):
            sockets.append(path)
    except OSError:
        pass
processes = 0
for pid in filter(str.isdigit, os.listdir("/proc")):
    try:
        with open("/proc/%s/comm" % pid) as f:
            program = f.read().strip()
        for part in "cmdline", "environ":
            with open("/proc/%s/%s" % (pid, part), "rb") as f:
                look("%s of %s" % (part, program), f.read())
        processes += 1
    except OSError:
        pass
with open("/proc/mounts") as f:
    mounts = [line.split()[:3] for line in f]
print(json.dumps({"user": os.getuid(), "found": sorted(found), "files": files, "processes": processes, "sockets": sockets,
                  "disks": [m for m in mounts if m[2] not in KERNEL],
                  "agent": sorted(k for k in os.environ if k.startswith("SSH_"))}))
