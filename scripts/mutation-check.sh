#!/bin/sh
# Does each test notice when the thing it tests is taken away? Break one
# protection at a time in a copy of the tree and expect the named test to fail.
# Needs root.
set -eu
src=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# check NAME TEST SED_EXPRESSION FILE...
check() {
	name=$1 test=$2 expr=$3
	shift 3
	rm -rf "$work/copy"
	cp -r "$src" "$work/copy"
	rm -rf "$work/copy/build"
	for f in "$@"; do
		sed -i "$expr" "$work/copy/$f"
		if cmp -s "$src/$f" "$work/copy/$f"; then
			echo "$name: the edit did not apply to $f" >&2
			exit 1
		fi
	done
	B=$work/copy/build
	sh "$work/copy/scripts/build.sh"
	if out=$(PODRUNTIME_BIN=$B/podruntime PROBE_BIN=$B/probe SERVER_BIN=$B/modelserver LOADGEN_BIN=$B/loadgen \
		"$B/integration.test" -test.run "^$test\$" -test.v 2>&1); then
		echo "NOT CAUGHT  $name: $test still passes"
	else
		echo "CAUGHT      $name: $test fails"
		echo "$out" | grep -E '_test.go:[0-9]+' | head -4
	fi
}

check "inherited descriptors are not closed" TestInheritedDescriptorsAreClosed \
	's/CloseRange(3, /CloseRange(1<<20, /' internal/pod/pod.go internal/pod/exec.go
check "/proc is left writable" TestProcIsProtected \
	's/procReadonly = \[\]string{.*}/procReadonly = []string{}/' internal/rootfs/rootfs.go
check "PID 1 stays dumpable" TestProcOfPID1IsClosed \
	's/PR_SET_DUMPABLE, 0,/PR_SET_DUMPABLE, 1,/' internal/pod/init.go
