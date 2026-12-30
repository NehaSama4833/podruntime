//go:build linux

package pod

import (
	"slices"
	"testing"

	"github.com/NehaSama4833/podruntime/internal/config"
)

func withCPU(quota int64, env ...string) *config.Spec {
	s := &config.Spec{Process: config.Process{Env: env}}
	if quota > 0 {
		s.Linux.Resources = &config.Resources{CPU: &config.CPU{Quota: quota, Period: 100000}}
	}
	return s
}

func TestThreadVariablesRoundTheLimitUp(t *testing.T) {
	for quota, want := range map[int64]string{25000: "1", 100000: "1", 150000: "2", 400000: "4"} {
		if env := Environment(withCPU(quota)); !slices.Contains(env, "OMP_NUM_THREADS="+want) || !slices.Contains(env, "GOMAXPROCS="+want) {
			t.Errorf("quota %d: %v", quota, env)
		}
	}
}

func TestThreadVariablesYieldToTheConfig(t *testing.T) {
	env := Environment(withCPU(100000, "OMP_NUM_THREADS=8", "PATH=/x"))
	if !slices.Contains(env, "OMP_NUM_THREADS=8") || slices.Contains(env, "OMP_NUM_THREADS=1") {
		t.Errorf("%v", env)
	}
	paths := 0
	for _, e := range env {
		if len(e) > 5 && e[:5] == "PATH=" {
			paths++
		}
	}
	if paths != 1 {
		t.Errorf("%d PATH entries", paths)
	}
}

func TestNoThreadVariablesWithoutALimitOrWhenOff(t *testing.T) {
	off := false
	s := withCPU(100000)
	s.ThreadHints = &off
	for _, spec := range []*config.Spec{withCPU(0), s} {
		if env := Environment(spec); len(env) != 1 {
			t.Errorf("%v", env)
		}
	}
}

func TestCapabilityMask(t *testing.T) {
	got, err := capabilityMask(&config.Capabilities{Bounding: []string{"CAP_CHOWN", "CAP_SYS_ADMIN", "CAP_BPF"}})
	if err != nil || got != 1|1<<21|1<<39 {
		t.Error(got, err)
	}
	if _, err := capabilityMask(&config.Capabilities{Bounding: []string{"CAP_EVERYTHING"}}); err == nil {
		t.Error("unknown names must be an error, not ignored")
	}
	if got, err := capabilityMask(nil); got != 0 || err != nil {
		t.Error("the default is no capabilities")
	}
}
