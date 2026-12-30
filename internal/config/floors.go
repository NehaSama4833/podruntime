//go:build !nofloors

package config

// Floors below which the pod's own processes cannot start, measured by the
// sweep in scripts/guest-bench.sh (results/vm/floors.csv).
const (
	MinMemory = 6 << 20
	// PID 1 and a Go workload are already 11 tasks, because pids.max counts
	// threads. 12 was the lowest value that always started; this leaves room.
	MinPids = 16
)
