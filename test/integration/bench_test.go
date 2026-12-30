//go:build integration && linux

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/NehaSama4833/podruntime/internal/config"
)

// timeRuns reports the median and tail of starting a command and waiting for it.
func timeRuns(b *testing.B, command func() *exec.Cmd) {
	var ms []float64
	for b.Loop() {
		start := time.Now()
		if out, err := command().CombinedOutput(); err != nil {
			b.Fatalf("%v %s", err, out)
		}
		ms = append(ms, float64(time.Since(start).Microseconds())/1000)
	}
	slices.Sort(ms)
	b.ReportMetric(ms[len(ms)/2], "p50-ms")
	b.ReportMetric(ms[len(ms)*99/100], "p99-ms")
}

// BenchmarkStart is the cost of the pod around a process that does nothing.
func BenchmarkStart(b *testing.B) {
	dir := b.TempDir()
	os.MkdirAll(filepath.Join(dir, "rootfs/bin"), 0o755)
	probe, err := os.ReadFile(os.Getenv("PROBE_BIN"))
	if err != nil {
		b.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "rootfs/bin/probe"), probe, 0o755)

	b.Run("plain-process", func(b *testing.B) {
		timeRuns(b, func() *exec.Cmd { return exec.Command(os.Getenv("PROBE_BIN"), "exit", "0") })
	})
	pod := func(name string, namespaces []string, r *config.Resources) {
		b.Run(name, func(b *testing.B) {
			s := spec("exit", "0")
			s.Linux.Namespaces, s.Hostname, s.Linux.Resources = nil, "", r
			for _, ns := range namespaces {
				s.Linux.Namespaces = append(s.Linux.Namespaces, config.Namespace{Type: ns})
			}
			writeSpec(&testing.T{}, dir, s)
			timeRuns(b, func() *exec.Cmd { return exec.Command(os.Getenv("PODRUNTIME_BIN"), "run", dir) })
		})
	}
	all := []string{"pid", "mount", "uts", "ipc", "network", "cgroup"}
	pod("pod-without-netns", []string{"pid", "mount", "uts", "ipc", "cgroup"}, nil)
	pod("pod", all, nil)
	if os.Getenv("PODRUNTIME_REQUIRE_CGROUP") == "1" {
		pod("pod-with-limits", all, &config.Resources{
			Memory: &config.Memory{Limit: 256 << 20}, CPU: &config.CPU{Quota: 400000, Period: 100000}, Pids: &config.Pids{Limit: 128},
		})
	}
}
