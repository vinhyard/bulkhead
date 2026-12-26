"""The guest image, built by Bulkhead itself, with a build job and the guest's half
of the checks added."""
import hashlib
import os
import subprocess
import urllib.request

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
PYTHON = ("https://www.python.org/ftp/python/3.14.0/Python-3.14.0.tgz",
          "88d2da4eed42fa9a5f42ff58a8bc8988881bd6c547e297e46682c2687638a851")


def sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def fetch(request, want, path):
    """Download to path unless a file with the wanted SHA-256 is already there."""
    if not (os.path.exists(path) and sha256(path) == want):
        part = path + ".part"
        with urllib.request.urlopen(request, timeout=60) as r, open(part, "wb") as f:
            for block in iter(lambda: r.read(1 << 20), b""):
                f.write(block)
        if sha256(part) != want:
            os.unlink(part)
            raise SystemExit("wrong checksum: " + path)
        os.rename(part, path)
    return path


def build(cache, guest_files):
    """Return the image's path. guest_files maps guest paths to Mac paths. The
    image is kept in cache until anything that goes into it changes."""
    files = dict(guest_files, **{"opt/python.tgz": fetch(PYTHON[0], PYTHON[1], os.path.join(cache, "python.tgz"))})
    done = subprocess.run(["go", "run", "./vmcheck/guestcheck", "image", cache, *("%s=%s" % f for f in files.items())],
                          cwd=ROOT, stdout=subprocess.PIPE, text=True, check=True)
    return done.stdout.strip()
