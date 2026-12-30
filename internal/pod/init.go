//go:build linux

package pod

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/NehaSama4833/podruntime/internal/config"
	"github.com/NehaSama4833/podruntime/internal/rootfs"
)

// Init is PID 1 of the pod. It returns the exit code of the process.
func Init() int {
	// Run by hand on the host, the mounts below would act on the host.
	if os.Getpid() != 1 {
		fmt.Fprintln(os.Stderr, "podruntime: internal command, only valid as PID 1 of a new PID namespace")
		return ExitRuntime
	}
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	cfg, status := os.NewFile(3, "config"), os.NewFile(4, "status")
	report := json.NewEncoder(status)
	fail := func(code int, err error) int {
		fmt.Fprintln(os.Stderr, "podruntime:", err)
		_ = report.Encode(message{Error: err.Error()})
		return code
	}

	// PID 1 runs the host's podruntime binary with full privileges. Being
	// non-dumpable stops the workload reaching it through /proc/1.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fail(ExitRuntime, err)
	}
	spec, err := readSpec(cfg)
	cfg.Close()
	if err != nil {
		return fail(ExitRuntime, err)
	}
	if spec.Hostname != "" {
		if err := unix.Sethostname([]byte(spec.Hostname)); err != nil {
			return fail(ExitRuntime, fmt.Errorf("sethostname: %w", err))
		}
	}
	if spec.Has("network") {
		if err := loopbackUp(); err != nil {
			return fail(ExitRuntime, fmt.Errorf("bringing up lo: %w", err))
		}
	}
	if err := rootfs.Setup(spec); err != nil {
		return fail(ExitRuntime, err)
	}

	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, forwarded...)

	child, code, err := startWorkload(spec)
	if err != nil {
		return fail(code, err)
	}
	_ = report.Encode(message{Ready: true})

	go func() {
		for s := range sigs {
			_ = syscall.Kill(child, s.(syscall.Signal))
		}
	}()

	// Reap everything: orphans in the pod are re-parented to PID 1. When the
	// workload exits, so does PID 1, and the kernel kills whatever is left.
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return fail(ExitRuntime, fmt.Errorf("wait: %w", err))
		}
		if pid != child {
			continue
		}
		if ws.Signaled() {
			_ = report.Encode(message{Signal: ws.Signal()})
			return 128 + int(ws.Signal())
		}
		return ws.ExitStatus()
	}
}

// startWorkload starts Exec and waits until it has either exec'd the workload
// (the error pipe closes with nothing in it) or failed.
func startWorkload(spec *config.Spec) (int, int, error) {
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return 0, ExitRuntime, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return 0, ExitRuntime, err
	}
	defer errR.Close()
	cmd := exec.Command("/proc/self/exe", ExecArg)
	cmd.Env = []string{"GOMAXPROCS=1"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{cfgR, errW}
	if err := cmd.Start(); err != nil {
		return 0, ExitRuntime, fmt.Errorf("starting the exec stage: %w", err)
	}
	cfgR.Close()
	errW.Close()
	go func() {
		_ = json.NewEncoder(cfgW).Encode(spec)
		cfgW.Close()
	}()

	msg, err := io.ReadAll(errR)
	if err != nil {
		return 0, ExitRuntime, err
	}
	if len(msg) == 0 {
		return cmd.Process.Pid, 0, nil
	}
	_ = cmd.Wait()
	code, text, _ := strings.Cut(string(msg), "\n")
	n, err := strconv.Atoi(code)
	if err != nil {
		n = ExitRuntime
	}
	return 0, n, errors.New(text)
}

func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}
