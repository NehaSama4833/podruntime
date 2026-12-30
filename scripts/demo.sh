#!/bin/sh
# A short tour: serve a model from a pod, look around inside, then run it out of
# memory. Needs root and cgroup v2. Without that, run it in the test VM:
#
#   scripts/build.sh && scripts/demo.sh          # on a cgroup v2 host, as root
#   scripts/vm.sh scripts/demo.sh results/demo   # anywhere with QEMU
set -eu
if [ -x /opt/podruntime ]; then bin=/opt; else bin=$(cd "$(dirname "$0")/.." && pwd)/build; fi
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
b=$(mktemp -d)
trap 'rm -rf "$b"' EXIT
mkdir -p "$b/rootfs/bin" "$b/models" "$b/sock"
cp "$bin/modelserver" "$bin/probe" "$b/rootfs/bin/"
"$bin/modelserver" gen -dim 1024 -layers 16 -out "$b/models/model.bin" # 64 MB
"$bin/podruntime" spec > "$b/config.json"

echo "== serve a model: 256 MB, 1 CPU, 128 tasks, no network"
"$bin/podruntime" run --id demo --report "$b/report.json" "$b" &
pid=$!
"$bin/loadgen" -socket "$b/sock/model.sock" -once
"$bin/loadgen" -socket "$b/sock/model.sock" -c 4 -d 5s
kill -TERM $pid
wait $pid || true
cat "$b/report.json"

echo "== what a process in the pod can see"
cp "$b/config.json" "$b/serve.json"
sed 's#"args": \[[^]]*\]#"args": ["/bin/probe", "info"]#' "$b/serve.json" > "$b/config.json"
"$bin/podruntime" run "$b"
echo

echo "== the same model with a 32 MB limit"
sed 's#268435456#33554432#' "$b/serve.json" > "$b/config.json"
code=0
"$bin/podruntime" run --report "$b/report.json" "$b" || code=$?
echo "exit code $code"
grep -E 'oom_killed|memory_peak_bytes' "$b/report.json"
