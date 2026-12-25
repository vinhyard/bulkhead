"""The network policies the checks use, in OpenShell's own format."""

GUEST_HOST = "host.openshell.internal"  # how a guest names the Mac
ALIASES = "host.docker.internal", "host.containers.internal"  # OpenShell takes these for the Mac too
# Ports on the Mac: the first three are in mac.py, the last is Bulkhead's gateway.
MODEL, LOOPBACK, EVERYWHERE, GATE = 18080, 18081, 18082, 18083

# Every endpoint says enforce. OpenShell's default is audit, which only logs a
# broken rule: in the measurement a denied request went through.
HEAD = """version: 1
filesystem_policy:
  include_workdir: true
  read_only: [/bin, /usr, /lib, /etc, /proc, /dev/urandom, /opt, /var/log]
  read_write: [/tmp, /dev/null]
network_policies:
  gateway:
    binaries:
      - path: "/**"
    endpoints:
"""
ENDPOINT = "      - {host: %s, port: %d, protocol: rest, enforcement: enforce, access: full}\n"


def policy(*endpoints):
    return HEAD + "".join(ENDPOINT % e for e in endpoints)


SEALED = policy((GUEST_HOST, MODEL))
GATED = policy((GUEST_HOST, GATE))
# The control: with these open, the probe must get through, or it proves nothing.
OPENED = policy((GUEST_HOST, MODEL), ("example.com", 443),
                *((host, port) for host in (GUEST_HOST, *ALIASES) for port in (LOOPBACK, EVERYWHERE)))
