#!/bin/sh
# Unit tests, then the integration tests on this machine's own kernel (as root).
# Tests that need cgroup v2 skip here if the host does not have it; run
# scripts/vm.sh scripts/guest-test.sh results to run everything.
set -eu
cd "$(dirname "$0")/.."
sh scripts/build.sh
mkdir -p results
CGO_ENABLED=0 go test -count=1 -v ./... > results/unit.log
B=$PWD/build
{
	echo "kernel: $(uname -r)"
	PODRUNTIME_BIN=$B/podruntime PROBE_BIN=$B/probe SERVER_BIN=$B/modelserver LOADGEN_BIN=$B/loadgen \
		$B/integration.test -test.v
} > results/integration-native.log 2>&1 || { cat results/integration-native.log; exit 1; }
grep -cE '^--- PASS' results/unit.log results/integration-native.log
grep -E '^--- SKIP' results/integration-native.log || true
