# podruntime

A small container runtime with one job: run one model-serving process (a "model pod") in its own box, with a memory and CPU limit on it. Linux namespaces, `pivot_root` and cgroup v2, written in Go with `golang.org/x/sys` as the only dependency.

It is not a Docker replacement and it is not OCI compliant. runc, crun and youki do this properly and completely, so use those for real work. This one is small enough to read in an evening, and it is set up to measure what the limits actually do to a model server.

## Try it

You need Linux, root, cgroup v2 and Go 1.26 or newer.

```sh
scripts/build.sh
sudo scripts/demo.sh
```

No cgroup v2, or you would rather not run this as root on your own machine? The same demo runs inside a throwaway QEMU VM (no KVM needed, just slow). I ran this as root on Ubuntu:

```sh
apt-get install qemu-system-x86 busybox-static cpio linux-image-virtual
scripts/vm.sh scripts/demo.sh results/demo
```

The demo serves a 64 MiB toy model from a pod, shows what a process inside can see, then gives the same model 32 MiB and lets the kernel kill it. Output from my run is in [results/demo.log](results/demo.log). Part of it:

```
== what a process in the pod can see
{"hostname":"model-pod","pid":7,"ppid":1,"uid":0,...,"CapEff":"0000000000000000",..."NoNewPrivs":"1"},
 "processes":[1,7],"interfaces":["lo:up"],...,"cgroup":"0::/", ...

== the same model with a 32 MB limit
podruntime: pod ffecfe69aec7 was OOM-killed at its 33554432 byte limit
exit code 137
```

To run your own bundle (a directory with `config.json` and `rootfs/`):

```sh
build/podruntime spec > mybundle/config.json
sudo build/podruntime run --report report.json mybundle
```

The report has the exit code, whether it was OOM-killed, setup time, peak memory, CPU throttling counters and how often the task limit was hit.

## What a pod gets

- Its own PID, mount, UTS, IPC, network and cgroup namespaces. The network has loopback only, so you talk to the model over a Unix socket in a bind mount.
- `pivot_root` into the rootfs, with the old root detached. There is a `"rootMode": "chroot-unsafe"` too, only there to show the difference.
- A fresh `/proc` with `sys`, `irq`, `bus`, `fs` and `sysrq-trigger` read-only and a few files like `kcore` masked. A small `/dev`, a tmpfs `/tmp`, bind mounts, and an optional read-only `/`.
- No capabilities unless you ask, `no_new_privs`, and an optional non-root uid.
- No file descriptors inherited from whoever started the runtime.
- `memory.max` with swap off, `memory.oom.group`, `cpu.max` and `pids.max`. The process is cloned straight into the cgroup (`clone3`), so it never runs unlimited.
- `GOMAXPROCS`, `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS` and `MKL_NUM_THREADS` set to match the CPU limit (`"threadHints": false` turns that off).
- A PID 1 that forwards signals and reaps zombies. SIGKILL after a grace period. If the runtime dies, the pod dies.

The config is a small subset of the [OCI runtime spec](https://github.com/opencontainers/runtime-spec/blob/v1.2.0/config-linux.md). Anything it does not know is an error. Silently skipping a `seccomp` block would run your process with less isolation than you asked for.

## Tests

| where | what ran | result | log |
|---|---|---|---|
| QEMU VM, kernel 6.8.0-163, cgroup v2 | 26 integration tests | 26 pass | [integration.log](results/integration.log) |
| host kernel 6.18, cgroup v1 only | same 26 | 18 pass, 8 skip (they need cgroup v2) | [integration-native.log](results/integration-native.log) |
| host | unit tests | 17 pass | [unit.log](results/unit.log) |

```sh
sudo scripts/test-native.sh
sudo scripts/vm.sh scripts/guest-test.sh results   # everything, with real cgroups
sudo scripts/mutation-check.sh
```

`mutation-check.sh` breaks one protection at a time and expects its test to fail ([mutation.log](results/mutation.log)). Stop closing inherited descriptors and a secret file shows up inside the pod. Leave `/proc/sys` writable and uid 0 with zero capabilities can open `kernel.core_pattern` for writing, which is a host-wide setting.

One check came out "not caught", on purpose left in the log. PID 1 marks itself non-dumpable, but removing that changes nothing the test can see, because the kernel already refuses to let a process with fewer capabilities read `/proc/1/environ`. The line stays as a second layer, and I can't claim a test covers it.

## Measurements

All of this is in the VM unless it says otherwise. The VM is emulated (no KVM), so compare rows with each other and don't read any number as "how fast this is". Raw data is in [results/vm](results/vm). `scripts/bench.sh` reruns it and `scripts/summarize.py` prints the longer tables.

### Startup

p50 / p99 in ms, from starting the runtime to a trivial program exiting.

| | VM (100 runs) | host, 6.18, no cgroups (500 runs) |
|---|---|---|
| plain process | 23.0 / 113 | 1.4 / 2.0 |
| pod without network namespace | 131 / 561 | 7.6 / 12.2 |
| pod | 131 / 168 | 8.0 / 9.9 |
| pod with cgroup limits | 166 / 249 | not measured |

On real hardware the namespaces add about 6.5 ms at p50. Against loading a model, that is nothing. The p99 column is noisy, so I would not read much into it.

PID 1 also lives inside the pod's memory limit. With PID 1 and one idle process the cgroup held 2.5 MiB.

### CPU limit

One model server, 4 concurrent clients, 10 seconds, median of 3 runs, 4 vCPUs.

| CPU limit | req/s | p99 ms |
|---|---|---|
| 0.5 | 9.9 | 678 |
| 1 | 22.8 | 230 |
| 2 | 45.1 | 134 |
| none | 85.6 | 67 |

### Telling the process about its limit

The pod has no `/sys/fs/cgroup`. Go 1.25 and newer [size `GOMAXPROCS` from the cgroup CPU limit](https://go.dev/doc/go1.25#container-aware-gomaxprocs), but in here there is nothing for it to read, and under a 1 CPU limit the server started 4 threads. The limit still holds. The extra threads just spend their time being throttled.

| limit | clients | threads set to limit: req/s, p50 / p99 ms | threads = 4 (host): req/s, p50 / p99 ms |
|---|---|---|---|
| 1 CPU | 1 | 21.5, 44 / 75 | 16.9, 77 / 90 |
| 1 CPU | 4 | 22.3, 178 / 252 | 20.7, 197 / 285 |
| 2 CPU | 1 | 29.4, 32 / 48 | 35.0, 28 / 42 |
| 2 CPU | 4 | 44.6, 88 / 137 | 41.6, 97 / 161 |

At 1 CPU with one client, matching the thread count was worth about 27% more throughput and a much lower p50. At 2 CPUs it was not a win: with one client the 4-thread run was faster, and the min-max ranges of the two overlap at both client counts. So the honest version is "it clearly helps when the limit is small compared to the machine", not "always set it".

### Who pays for the model weights

256 MiB of weights on an ext4 disk, 2 runs each. "warm" means the host had already read the file, so it was in the page cache.

| how it loads | page cache | limit | served a request | peak charged to the pod |
|---|---|---|---|---|
| `read` into memory | cold | 1 GiB | yes | 517 MiB |
| `read` into memory | warm | 1 GiB | yes | 261 MiB |
| `read` into memory | cold or warm | 128 MiB | no, OOM-killed | |
| `mmap` | cold | 1 GiB | yes | 261 MiB |
| `mmap` | cold | 128 MiB | yes | 128 MiB (at the limit) |
| `mmap` | warm | 1 GiB or 128 MiB | yes | 4 MiB |

The kernel charges a page to whichever cgroup [brought it in first](https://docs.kernel.org/admin-guide/cgroup-v2.html#memory-ownership). So the same model costs a pod 4 MiB or 517 MiB depending on how it loads the file and who touched the file before. If you pack pods onto a machine by their memory limits, that matters. A 256 MiB model also answered under a 128 MiB limit with `mmap`, because file pages can be dropped and read again. It answered one request. I did not measure how slow steady traffic would be like that.

## Things that went wrong

- **The task limit floor was wrong.** The first version accepted `pids.limit` from 4 up. A pod cannot start that small, because `pids.max` counts threads and PID 1 plus a Go program is already around 11. Measured with the floors compiled out: 0 of 20 starts at 8, 3 at 10, 13 at 11, 20 at 12 ([floors.csv](results/vm/floors.csv)). The floor is now 16, and a test starts a pod ten times at the exact minimums.
- **A test assumed peak memory can't pass the limit.** It failed once with `memory.peak` 4096 bytes over `memory.max`. The kernel docs say usage can go over temporarily, so the test now allows a little slack.
- **The descriptor leak test had a hole.** It let through anything under `/sys/fs/cgroup`, which is exactly where the runtime itself holds a descriptor open. The exception is gone.

## What it does not do

- **No user namespace.** Root in the pod is uid 0 to the kernel. Capabilities are dropped, but this is not rootless.
- **No seccomp, AppArmor or SELinux.** Every syscall is reachable.
- **No defence against the [CVE-2019-5736](https://security-tracker.debian.org/tracker/CVE-2019-5736) class**, where a root process in a container gets at the runtime's own binary. runc [runs itself from a sealed copy](https://github.com/opencontainers/runc/tree/main/libcontainer/exeseal) for this. I don't.
- stdin, stdout and stderr are the caller's, passed straight through. There is no pty.
- Loopback networking only. No images, layers or pulling. No GPUs.
- Tried on x86_64 only: kernel 6.8 in a VM, and 6.18 for the namespace tests. Not tried on arm64 or WSL2.

Don't run code you don't trust in this.

## Reading

- [cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- [pivot_root(2)](https://man7.org/linux/man-pages/man2/pivot_root.2.html), [pid_namespaces(7)](https://man7.org/linux/man-pages/man7/pid_namespaces.7.html), [capabilities(7)](https://man7.org/linux/man-pages/man7/capabilities.7.html)
- [OCI runtime spec](https://github.com/opencontainers/runtime-spec)
- [CVE-2024-21626](https://nvd.nist.gov/vuln/detail/CVE-2024-21626), a leaked descriptor in runc that led out of the container. It is why inherited descriptors get their own test here.
