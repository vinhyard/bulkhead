"""Build the guest image: a pinned public Debian image as one root file system,
with Claude Code, a build job and the guest's half of the checks added."""
import concurrent.futures
import hashlib
import json
import os
import re
import tarfile
import urllib.error
import urllib.request

BASE = "library/buildpack-deps"
BASE_DIGEST = "sha256:a556c52e488a47b88cdde6468674482a942fdfa64fe73c759999e62ec7e021e7"  # trixie, arm64
REGISTRY = "https://registry-1.docker.io/v2/%s/" % BASE

CLAUDE = ("https://registry.npmjs.org/@anthropic-ai/claude-code-linux-arm64/-/claude-code-linux-arm64-2.1.355.tgz",
          "eae57362424a75a9fea45cbaa5fa3f932f88e512c9b36296136be90abb3ef4e2")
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


class Registry:
    """Reads one public repository without an account."""

    def __init__(self):
        try:
            urllib.request.urlopen(REGISTRY + "manifests/" + BASE_DIGEST, timeout=60)
            raise SystemExit("the registry no longer asks for a token")
        except urllib.error.HTTPError as e:
            ask = dict(re.findall(r'(\w+)="([^"]*)"', e.headers["WWW-Authenticate"]))
        url = "%s?service=%s&scope=repository:%s:pull" % (ask["realm"], ask["service"], BASE)
        with urllib.request.urlopen(url, timeout=60) as r:
            self.token = json.load(r)["token"]

    def request(self, path):
        r = urllib.request.Request(REGISTRY + path, headers={
            "Accept": "application/vnd.oci.image.manifest.v1+json, */*"})
        # Unredirected: the storage host the registry sends us to must not get it.
        r.add_unredirected_header("Authorization", "Bearer " + self.token)
        return r


def layers(cache):
    registry = Registry()
    want = BASE_DIGEST.split(":")[1]
    with open(fetch(registry.request("manifests/" + BASE_DIGEST), want, os.path.join(cache, want))) as f:
        digests = [layer["digest"] for layer in json.load(f)["layers"]]

    def layer(digest):
        want = digest.split(":")[1]
        return fetch(registry.request("blobs/" + digest), want, os.path.join(cache, want))
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        return list(pool.map(layer, digests))


def clean(name):
    return os.path.normpath(name).lstrip("/")


def visible(paths):
    """Map each file to the layer it is seen from, once later layers have
    replaced and deleted files of earlier ones."""
    seen = {}
    for i, path in enumerate(paths):
        with tarfile.open(path) as t:
            for m in t:
                name = clean(m.name)
                folder, base = os.path.split(name)
                if base == ".wh..wh..opq":
                    gone = [k for k in seen if k.startswith(folder + "/") and seen[k] < i]
                elif base.startswith(".wh."):
                    target = os.path.join(folder, base[4:])
                    gone = [k for k in seen if k == target or k.startswith(target + "/")]
                else:
                    gone = []
                    seen[name] = i
                for k in gone:
                    del seen[k]
    return seen


def build(cache, guest_files):
    """Return the image's path. guest_files maps guest paths to Mac paths. The
    image is kept in cache until anything that goes into it changes."""
    parts = [sha256(path) for path in [__file__, *guest_files.values()]]
    out = os.path.join(cache, "guest-%s.tar" % hashlib.sha256("".join(parts).encode()).hexdigest()[:16])
    if os.path.exists(out):
        return out
    print("building the guest image", flush=True)
    for name in os.listdir(cache):
        if name.startswith("guest-"):
            os.unlink(os.path.join(cache, name))
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        base = pool.submit(layers, cache)
        claude = pool.submit(fetch, CLAUDE[0], CLAUDE[1], os.path.join(cache, "claude.tgz"))
        python = pool.submit(fetch, PYTHON[0], PYTHON[1], os.path.join(cache, "python.tgz"))
    paths = base.result()
    seen = visible(paths)
    with tarfile.open(out + ".part", "w") as image:
        for i, path in enumerate(paths):
            with tarfile.open(path) as t:
                for m in t:
                    name = clean(m.name)
                    if seen.get(name) != i or name == ".":
                        continue
                    m.name = name
                    image.addfile(m, t.extractfile(m) if m.isreg() else None)

        def add(f, size, name, mode):
            info = tarfile.TarInfo(name)
            info.size, info.mode = size, mode
            image.addfile(info, f)
        with tarfile.open(claude.result()) as t:
            m = t.getmember("package/claude")
            add(t.extractfile(m), m.size, "usr/local/bin/claude", 0o755)
        for name, path in dict(guest_files, **{"opt/python.tgz": python.result()}).items():
            with open(path, "rb") as f:
                add(f, os.path.getsize(path), name, 0o644)
    os.rename(out + ".part", out)
    return out
