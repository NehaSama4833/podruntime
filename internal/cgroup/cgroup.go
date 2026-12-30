// Package cgroup creates and reads cgroup v2 groups. cgroup v1 is not supported.
package cgroup

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NehaSama4833/podruntime/internal/config"
)

// Parent is the directory under the cgroup2 mount that holds all pods.
const Parent = "podruntime"

// ErrNoCgroup2 means this host has no usable unified hierarchy.
var ErrNoCgroup2 = errors.New("no cgroup v2 hierarchy with the needed controllers")

// Find returns the cgroup2 mount point listed in a mountinfo file.
func Find(mountinfo string) (string, error) {
	f, err := os.Open(mountinfo)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// "... mountpoint opts [optional] - fstype source superopts"
		before, after, ok := strings.Cut(sc.Text(), " - ")
		fields := strings.Fields(before)
		if ok && len(fields) > 4 && strings.HasPrefix(after, "cgroup2 ") {
			return fields[4], nil
		}
	}
	return "", ErrNoCgroup2
}

type Group struct{ Path string }

// Needed lists the controllers a resource block requires.
func Needed(r *config.Resources) []string {
	var c []string
	if r.Memory != nil {
		c = append(c, "memory")
	}
	if r.CPU != nil {
		c = append(c, "cpu")
	}
	if r.Pids != nil {
		c = append(c, "pids")
	}
	return c
}

// Create makes root/podruntime/name and writes the limits into it.
func Create(root, name string, r *config.Resources) (*Group, error) {
	have, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoCgroup2, err)
	}
	available := map[string]bool{}
	for _, c := range strings.Fields(string(have)) {
		available[c] = true
	}
	need := Needed(r)
	for _, c := range need {
		if !available[c] {
			return nil, fmt.Errorf("%w: %q is not available in %s (is it mounted as cgroup v1?)", ErrNoCgroup2, c, root)
		}
	}

	parent := filepath.Join(root, Parent)
	if err := os.Mkdir(parent, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	// A controller shows up in a child only if every ancestor delegates it.
	for _, dir := range []string{root, parent} {
		for _, c := range need {
			if err := write(dir, "cgroup.subtree_control", "+"+c); err != nil {
				return nil, fmt.Errorf("enabling %s in %s: %w", c, dir, err)
			}
		}
	}

	g := &Group{Path: filepath.Join(parent, name)}
	if err := os.Mkdir(g.Path, 0o755); err != nil {
		return nil, err
	}
	if err := g.apply(r); err != nil {
		_ = os.Remove(g.Path)
		return nil, err
	}
	return g, nil
}

// Settings are the files written for a resource block, in order.
func Settings(r *config.Resources) [][2]string {
	var s [][2]string
	add := func(file, value string) { s = append(s, [2]string{file, value}) }
	if m := r.Memory; m != nil {
		add("memory.max", strconv.FormatInt(m.Limit, 10))
		swap := int64(0)
		if m.Swap != nil {
			swap = *m.Swap - m.Limit
		}
		add("memory.swap.max", strconv.FormatInt(swap, 10))
		// One OOM kills the whole pod instead of leaving half a model server.
		add("memory.oom.group", "1")
	}
	if c := r.CPU; c != nil {
		add("cpu.max", fmt.Sprintf("%d %d", c.Quota, c.Period))
	}
	if p := r.Pids; p != nil {
		add("pids.max", strconv.FormatInt(p.Limit, 10))
	}
	return s
}

func (g *Group) apply(r *config.Resources) error {
	for _, kv := range Settings(r) {
		err := write(g.Path, kv[0], kv[1])
		// Kernels built without swap have no memory.swap.max, and no swap either.
		if errors.Is(err, fs.ErrNotExist) && kv[0] == "memory.swap.max" {
			continue
		}
		if err != nil {
			return fmt.Errorf("writing %s=%s: %w", kv[0], kv[1], err)
		}
	}
	return nil
}

func write(dir, file, value string) error {
	f, err := os.OpenFile(filepath.Join(dir, file), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Stats are read after the pod exits. A zero value means the kernel did not
// report the file (for example memory.peak needs Linux 5.19).
type Stats struct {
	MemoryPeak     int64 `json:"memory_peak_bytes"`
	OOMKills       int64 `json:"oom_kills"`
	CPUUsageUsec   int64 `json:"cpu_usage_usec"`
	Periods        int64 `json:"cpu_nr_periods"`
	Throttled      int64 `json:"cpu_nr_throttled"`
	ThrottledUsec  int64 `json:"cpu_throttled_usec"`
	PidsMaxRefused int64 `json:"pids_limit_hits"`
}

func (g *Group) Stats() Stats {
	cpu := g.keyed("cpu.stat")
	return Stats{
		MemoryPeak:     g.number("memory.peak"),
		OOMKills:       g.keyed("memory.events")["oom_kill"],
		CPUUsageUsec:   cpu["usage_usec"],
		Periods:        cpu["nr_periods"],
		Throttled:      cpu["nr_throttled"],
		ThrottledUsec:  cpu["throttled_usec"],
		PidsMaxRefused: g.keyed("pids.events")["max"],
	}
}

func (g *Group) number(file string) int64 {
	b, err := os.ReadFile(filepath.Join(g.Path, file))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func (g *Group) keyed(file string) map[string]int64 {
	m := map[string]int64{}
	b, err := os.ReadFile(filepath.Join(g.Path, file))
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			m[f[0]], _ = strconv.ParseInt(f[1], 10, 64)
		}
	}
	return m
}

// Kill sends SIGKILL to every process in the group (Linux 5.14+).
func (g *Group) Kill() error { return write(g.Path, "cgroup.kill", "1") }

// Destroy removes the group. The kernel reports EBUSY until the last process
// has finished exiting, so it retries for a short while.
func (g *Group) Destroy() error {
	var err error
	for i := 0; i < 200; i++ {
		err = os.Remove(g.Path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) {
			return err
		}
		_ = g.Kill()
		time.Sleep(5 * time.Millisecond)
	}
	return err
}
