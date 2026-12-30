#!/bin/sh
# Run every experiment in the VM. Takes roughly 10 minutes without KVM; do not
# run other heavy work at the same time.
set -eu
cd "$(dirname "$0")/.."
sh scripts/build.sh
disk=$(mktemp -d)
trap 'rm -rf "$disk"' EXIT
mkdir "$disk/files"
# 268 MB of weights on a real filesystem, so they go through the page cache.
build/modelserver gen -dim 2048 -layers 16 -out "$disk/files/model.bin"
mke2fs -q -t ext4 -d "$disk/files" "$disk/weights.img" 384M
DISK="$disk/weights.img" VM_TIMEOUT=1500 sh scripts/vm.sh scripts/guest-bench.sh results/vm
# The namespace part of the startup cost, without emulation, on this machine.
PODRUNTIME_BIN="$PWD/build/podruntime" PROBE_BIN="$PWD/build/probe" \
	build/integration.test -test.run '^$' -test.bench Start -test.benchtime 500x > results/startup-native.txt
cat results/startup-native.txt
