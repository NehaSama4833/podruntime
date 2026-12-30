package cgroup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/NehaSama4833/podruntime/internal/config"
)

func file(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFind(t *testing.T) {
	hybrid := "35 25 0:30 / /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n" +
		"42 25 0:37 / /sys/fs/cgroup/unified rw,nosuid shared:9 - cgroup2 cgroup2 rw\n"
	got, err := Find(file(t, hybrid))
	if err != nil || got != "/sys/fs/cgroup/unified" {
		t.Errorf("%q %v", got, err)
	}
	if _, err := Find(file(t, "35 25 0:30 / /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n")); !errors.Is(err, ErrNoCgroup2) {
		t.Errorf("v1 only: %v", err)
	}
}

// On a hybrid host the unified tree exists but has none of the controllers.
func TestCreateNamesTheMissingController(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("hugetlb\n"), 0o644)
	_, err := Create(root, "x", &config.Resources{Memory: &config.Memory{Limit: 64 << 20}})
	if !errors.Is(err, ErrNoCgroup2) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, Parent)); !os.IsNotExist(err) {
		t.Error("nothing should have been created")
	}
}

func TestSettings(t *testing.T) {
	swap := int64(96 << 20)
	got := Settings(&config.Resources{
		Memory: &config.Memory{Limit: 64 << 20, Swap: &swap},
		CPU:    &config.CPU{Quota: 50000, Period: 100000},
		Pids:   &config.Pids{Limit: 32},
	})
	want := [][2]string{
		{"memory.max", "67108864"}, {"memory.swap.max", "33554432"}, {"memory.oom.group", "1"},
		{"cpu.max", "50000 100000"}, {"pids.max", "32"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

func TestNoSwapUnlessAsked(t *testing.T) {
	got := Settings(&config.Resources{Memory: &config.Memory{Limit: 64 << 20}})
	if got[1] != [2]string{"memory.swap.max", "0"} {
		t.Errorf("%v", got)
	}
}

func TestStats(t *testing.T) {
	g := &Group{Path: t.TempDir()}
	for name, content := range map[string]string{
		"memory.peak":   "1234\n",
		"memory.events": "low 0\nhigh 0\nmax 3\noom 1\noom_kill 2\n",
		"cpu.stat":      "usage_usec 900\nnr_periods 10\nnr_throttled 4\nthrottled_usec 77\n",
	} {
		os.WriteFile(filepath.Join(g.Path, name), []byte(content), 0o644)
	}
	want := Stats{MemoryPeak: 1234, OOMKills: 2, CPUUsageUsec: 900, Periods: 10, Throttled: 4, ThrottledUsec: 77}
	if got := g.Stats(); got != want {
		t.Errorf("%+v", got)
	}
}
