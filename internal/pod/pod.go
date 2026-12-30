//go:build linux

// Package pod runs one bundle. It is three processes:
//
//	Run   (on the host) creates the cgroup and clones into new namespaces
//	Init  (PID 1 in the pod) builds the filesystem, forwards signals, reaps
//	Exec  (PID 2) drops privileges and execs the workload
package pod

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/NehaSama4833/podruntime/internal/cgroup"
	"github.com/NehaSama4833/podruntime/internal/config"
)

// Exit codes for failures of the runtime itself, the same ones Docker uses.
const (
	ExitRuntime  = 125
	ExitNoExec   = 126
	ExitNotFound = 127
)

const (
	InitArg = "__init"
	ExecArg = "__exec"
)

type Options struct {
	ID    string        // cgroup name; random when empty
	Grace time.Duration // SIGTERM to SIGKILL
}

type Report struct {
	ID          string            `json:"id"`
	ExitCode    int               `json:"exit_code"`
	Signal      string            `json:"signal,omitempty"`
	OOMKilled   bool              `json:"oom_killed"`
	SetupMillis float64           `json:"setup_ms"`
	WallMillis  float64           `json:"wall_ms"`
	Limits      *config.Resources `json:"limits,omitempty"`
	Usage       *cgroup.Stats     `json:"usage,omitempty"`
	Error       string            `json:"error,omitempty"`
}

// message is one JSON line from Init to Run.
type message struct {
	Ready  bool           `json:"ready,omitempty"`
	Error  string         `json:"error,omitempty"`
	Signal syscall.Signal `json:"signal,omitempty"`
}

var namespaceFlags = map[string]uintptr{
	"pid":     unix.CLONE_NEWPID,
	"mount":   unix.CLONE_NEWNS,
	"uts":     unix.CLONE_NEWUTS,
	"ipc":     unix.CLONE_NEWIPC,
	"network": unix.CLONE_NEWNET,
	// "cgroup" is unshared later, in Exec: a namespace created by clone would
	// be rooted at the parent's cgroup, not the pod's.
}

var forwarded = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}

// Run starts the pod and waits for it. The error is for runtime failures; the
// workload's own failure is only in the report's exit code.
func Run(spec *config.Spec, opt Options) (Report, error) {
	start := time.Now()
	rep := Report{ID: opt.ID, ExitCode: ExitRuntime, Limits: spec.Linux.Resources}
	if rep.ID == "" {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return rep, err
		}
		rep.ID = hex.EncodeToString(b)
	}
	if opt.Grace == 0 {
		opt.Grace = 10 * time.Second
	}

	// Pdeathsig is tied to the parent thread, so this thread must stay alive.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var flags uintptr
	for _, n := range spec.Linux.Namespaces {
		flags |= namespaceFlags[n.Type]
	}
	attr := &syscall.SysProcAttr{Cloneflags: flags, Pdeathsig: syscall.SIGKILL}

	var group *cgroup.Group
	if r := spec.Linux.Resources; r != nil && len(cgroup.Needed(r)) > 0 {
		root, err := cgroup.Find("/proc/self/mountinfo")
		if err != nil {
			return rep, err
		}
		if group, err = cgroup.Create(root, rep.ID, r); err != nil {
			return rep, err
		}
		defer group.Destroy()
		dir, err := os.Open(group.Path)
		if err != nil {
			return rep, err
		}
		defer dir.Close()
		// clone3 puts the child in the cgroup before it runs one instruction,
		// so there is no window where it is unlimited.
		attr.UseCgroupFD, attr.CgroupFD = true, int(dir.Fd())
	}

	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return rep, err
	}
	statusR, statusW, err := os.Pipe()
	if err != nil {
		return rep, err
	}
	defer statusR.Close()

	// Whatever the caller left open (a shell's "9<secret") must not reach the
	// pod. Marking it close-on-exec here drops it at the first exec.
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return rep, fmt.Errorf("close_range: %w", err)
	}

	cmd := exec.Command("/proc/self/exe", InitArg)
	cmd.Env = []string{"GOMAXPROCS=1"} // fewer threads and less memory in the pod
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{cfgR, statusW}
	cmd.SysProcAttr = attr

	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, forwarded...)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		return rep, fmt.Errorf("starting the pod: %w", err)
	}
	cfgR.Close()
	statusW.Close()
	go func() {
		_ = json.NewEncoder(cfgW).Encode(spec)
		cfgW.Close()
	}()

	done := make(chan struct{})
	defer close(done)
	go func() {
		var deadline <-chan time.Time
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
				if deadline == nil && (s == syscall.SIGTERM || s == syscall.SIGINT) {
					deadline = time.After(opt.Grace)
				}
			case <-deadline:
				// Killing PID 1 kills everything in its PID namespace.
				_ = cmd.Process.Kill()
			case <-done:
				return
			}
		}
	}()

	lines := bufio.NewReader(statusR)
	first, ready := readMessage(lines)
	if ready && first.Ready {
		rep.SetupMillis = millis(time.Since(start))
	}

	waitErr := cmd.Wait()
	rep.WallMillis = millis(time.Since(start))
	if group != nil {
		s := group.Stats()
		rep.Usage, rep.OOMKilled = &s, s.OOMKills > 0
	}
	state := cmd.ProcessState
	if state == nil {
		return rep, waitErr
	}
	ws := state.Sys().(syscall.WaitStatus)
	switch {
	case ws.Signaled():
		rep.ExitCode, rep.Signal = 128+int(ws.Signal()), unix.SignalName(ws.Signal())
	default:
		rep.ExitCode = ws.ExitStatus()
	}
	if last, ok := readMessage(lines); ok && last.Signal != 0 {
		rep.Signal = unix.SignalName(last.Signal)
	}
	switch {
	case first.Error != "":
		rep.Error = first.Error
	case !first.Ready && rep.OOMKilled:
		rep.Error = "out of memory while the pod was starting"
	case !first.Ready:
		rep.Error = "the pod died before the workload started"
	}
	if rep.Error != "" {
		return rep, fmt.Errorf("%s", rep.Error)
	}
	return rep, nil
}

func readMessage(r *bufio.Reader) (message, bool) {
	var m message
	line, err := r.ReadBytes('\n')
	if err != nil {
		return m, false
	}
	return m, json.Unmarshal(line, &m) == nil
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func readSpec(r io.Reader) (*config.Spec, error) {
	var s config.Spec
	if err := json.NewDecoder(r).Decode(&s); err != nil {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	return &s, nil
}
