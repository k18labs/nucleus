# Container image

The checked-in Dockerfile builds a Linux image for amd64 or arm64. It uses a
versioned Go build image and a digest-pinned Distroless Debian 13 runtime. The
runtime contains only the static server and its runtime files, runs as UID/GID
`65532:65532`, and has no shell. Its persistent `/var/lib/nucleus` directory
must be writable by that UID. The root filesystem can remain read-only; mount a
small writable `/tmp` if the runtime needs temporary files.

Build locally for amd64:

```sh
docker buildx build --platform linux/amd64 --tag nucleus:local --load .
docker image inspect --format '{{.Config.User}}' nucleus:local
```

The image inspect command should print `65532:65532`. Prepare a host directory
for standalone data and make it writable by that UID on Linux:

```sh
mkdir -p ./nucleus-data
sudo chown 65532:65532 ./nucleus-data
docker run --rm --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  --mount type=bind,src="$(pwd)/nucleus-data",target=/var/lib/nucleus \
  nucleus:local init --config /var/lib/nucleus/nucleus.toml
```

`init` writes the config, SQLite database, local object store, protected key,
and one-time operator enrollment file under the mounted directory. The
generated config defaults to loopback listeners for local use. Before serving
from a container, edit the host copy of `nucleus-data/nucleus.toml` for the
intended network addresses and HTTPS certificate/key paths. Mount those
certificates read-only at the configured container paths. Keep the key file
private and back it up separately from the database. Do not expose the server
with loopback-only defaults and assume that port publishing changes the
listener address.

Start the service with a read-only root filesystem and the same data mount:

```sh
docker run --detach --name nucleus --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  --mount type=bind,src="$(pwd)/nucleus-data",target=/var/lib/nucleus \
  --publish 8080:8080 --publish 9090:9090 \
  nucleus:local
```

Use HTTPS and explicit trusted proxy settings before binding to a non-loopback
address. Protect the data mount and TLS material with host permissions. The
default image command serves using `/var/lib/nucleus/nucleus.toml`; the CLI can
be invoked with a different command by appending it after the image name.

On each version tag, the release workflow builds and inspects amd64 and arm64
images, verifies the configured non-root UID, runs the amd64 image with a
read-only root, then initializes and checks a fresh named volume. It adds
Docker-loadable archives and per-architecture image SPDX SBOMs to the draft
release. The workflow does not push images to a registry; publishing the draft
remains a maintainer action.

## Function worker isolation status

Function invocation is disabled and the `nucleus-worker` executable is not
included in release images while its isolation gate remains open. The Linux
amd64/arm64 launcher code requires a delegated cgroup v2 memory controller and
configures each child cgroup for a 512 MiB `memory.max` and
`memory.oom.group=1` before starting the worker. If the controller is absent
or cannot be configured, launch fails closed before artifact bytes are sent.
The launcher admits at most four workers per nucleus process. This would cap
worker memory at 2 GiB per process when delegation is active; deployments must
also bound the parent service and its other memory use.

The cgroup root defaults to `/sys/fs/cgroup`. The launcher derives a `workers`
sibling from its unified `/proc/self/cgroup` membership. Under a delegated
systemd unit with `DelegateSubgroup=nucleus`, that sibling is directly beneath
the unit cgroup, while the service process remains in the `nucleus` child.
The delegated unit cgroup must expose the memory controller and permit child
creation. An optional `NUCLEUS_WORKER_CGROUP_ROOT` can name a directory
explicitly, but it must be service-owned beneath `/sys/fs/cgroup` and expose
`cgroup.controllers`. The launcher rejects paths outside that hierarchy,
verifies ownership, and verifies the child process's cgroup membership before
sending module bytes. Do not mount the entire host cgroup tree writable into a
container. A broad writable mount or parent-container memory limit alone is
not sufficient.

The current Distroless Docker image does not create or delegate this subtree,
so worker invocation still fails closed there. The required deployment
arrangement is not yet validated: nucleus must run inside a delegated subtree
with the memory controller enabled for worker children. The launcher only
creates/removes invocation children and never changes a parent controller.
A deployment test must confirm `memory` is available to children, the nucleus
UID can create/remove them, the child is placed before execution, and its
configured limit is enforced. The aggregate parent limit must exceed worker
and service memory requirements. Current fake-tree tests and a root-owned
file-semantics probe do not establish these runtime properties. Invocation
remains disabled pending a non-root deployment test, native arm64 execution,
adversarial module escape testing, resource-envelope measurements, and
independent security review.

### systemd host validation template

For a direct Linux host deployment, systemd can delegate the service subtree
to the unprivileged nucleus account. This is a host-specific validation
template, not a supported invocation profile or a claim that every systemd
version configures the same layout. The delegated parent must have no processes
when its memory controller is enabled for children. On systemd versions with
`DelegateSubgroup=`, use it to place the nucleus process in a subgroup and
leave the unit cgroup available as the parent for nucleus-managed worker
children. Older systemd versions need a separately reviewed unit layout that
places the main process in a subgroup before enabling child controllers.

Example unit override:

```ini
[Service]
User=nucleus
Group=nucleus
Delegate=yes
DelegateControllers=memory
DelegateSubgroup=nucleus
MemoryMax=2G
Environment=NUCLEUS_WORKER_CGROUP_ROOT=/sys/fs/cgroup/system.slice/nucleus.service/workers
```

The `NUCLEUS_WORKER_CGROUP_ROOT` value above is illustrative only. Confirm the
actual systemd cgroup path with `systemctl show nucleus.service -p ControlGroup`
and ensure the configured `workers` directory is below the delegated unit
cgroup and is a sibling of the `nucleus` subgroup. `Delegate=yes` makes the subtree available to the service but does not
enable controllers: a privileged systemd setup action or reviewed provisioning
step must enable `memory` in the delegated parent's `cgroup.subtree_control`
before nucleus starts. Ensure the service account owns the delegated subtree
and can create/remove worker children. The nucleus launcher creates/removes
per-invocation children and never modifies parent controller delegation.
Systemd's delegation contract explicitly leaves controller enabling to the
delegatee; see the [systemd cgroup delegation guide](https://systemd.io/CGROUP_DELEGATION/)
and [`systemd.resource-control`](https://freedesktop.org/software/systemd/man/latest/systemd.resource-control.html).

Before treating a host as a candidate for worker execution, record and verify:

```sh
systemctl show nucleus.service -p ControlGroup -p Delegate -p DelegateControllers -p DelegateSubgroup
cat /sys/fs/cgroup/<unit-control-group>/cgroup.controllers
cat /sys/fs/cgroup/<unit-control-group>/cgroup.subtree_control
stat -c '%U:%G %a %n' /sys/fs/cgroup/<unit-control-group>
```

`memory` must be available in both controller files. As the nucleus account,
create and remove a disposable child under the configured worker parent, then
run the opt-in tests with `NUCLEUS_TEST_CGROUP_ROOT` set to that directory:

```sh
go test ./internal/functionworker -run 'TestWorkerCgroupKernelPlacement|TestIsolatedWorkerWithDelegatedCgroup|TestIsolatedWorkerMemoryLimitUnderDelegatedCgroup' -count=1 -v
```

The memory-limit test creates a 64 MiB child cgroup and starts a bounded helper
process in it. The helper touches 128 MiB and must be killed by the cgroup
memory limit; the test checks its placement and the `memory.events` `oom_kill`
counter. `TestIsolatedWorkerWithDelegatedCgroup` separately verifies the real
worker handshake and echo execution under the configured delegated parent.
Together these check kernel memory enforcement and worker placement/execution,
but they do not run a memory-exhausting WASM module through the worker protocol.
Run and retain the output from the same procedure on supported Linux amd64 and
arm64 hosts. Restore the unit and controller state after validation. Until
captured non-root end-to-end runs pass these checks, leave invocation disabled
and omit `nucleus-worker` from release artifacts.

WSL2 probe (Ubuntu 24.04, x86_64, kernel 6.18.58.1-microsoft-standard-WSL2,
December 10, 2026): cgroup v2 exposed `cpu memory pids` at the root, but
enabling `+memory` under `/non-systemd` failed with `Device or resource busy`.
The opt-in worker integration consequently failed closed before protocol
completion. This is not supported-host isolation evidence; use a delegated
systemd host or container runtime that passes the procedure above.
