//go:build linux

package pod

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/NehaSama4833/podruntime/internal/config"
)

// Exec is the last thing that runs before the workload. It only returns when
// something failed.
func Exec() int {
	// Capabilities, no_new_privs and unshare are per thread, and execve keeps
	// the credentials of the thread that calls it.
	runtime.LockOSThread()

	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	cfg, errPipe := os.NewFile(3, "config"), os.NewFile(4, "error")
	fail := func(code int, err error) int {
		fmt.Fprintf(errPipe, "%d\n%v", code, err)
		return code
	}
	spec, err := readSpec(cfg)
	if err != nil {
		return fail(ExitRuntime, err)
	}
	if spec.Has("cgroup") {
		if err := unix.Unshare(unix.CLONE_NEWCGROUP); err != nil {
			return fail(ExitRuntime, fmt.Errorf("unshare cgroup namespace: %w", err))
		}
	}
	if err := dropPrivileges(spec); err != nil {
		return fail(ExitRuntime, err)
	}
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fail(ExitRuntime, fmt.Errorf("close_range: %w", err))
	}
	if err := unix.Chdir(spec.Process.Cwd); err != nil {
		return fail(ExitRuntime, fmt.Errorf("chdir %s: %w", spec.Process.Cwd, err))
	}
	args := spec.Process.Args
	err = syscall.Exec(args[0], args, Environment(spec))
	code := ExitNoExec
	if errors.Is(err, fs.ErrNotExist) {
		code = ExitNotFound
	}
	return fail(code, fmt.Errorf("exec %s: %w", args[0], err))
}

// threadVars size the worker pools of common model-serving libraries.
var threadVars = []string{"GOMAXPROCS", "OMP_NUM_THREADS", "OPENBLAS_NUM_THREADS", "MKL_NUM_THREADS"}

// Environment is the workload's environment. A pod limited to 1 CPU on a
// 64-core host still sees 64 cores, so unless the config says otherwise the
// thread pool variables are set from the CPU limit.
func Environment(spec *config.Spec) []string {
	env := append([]string{}, spec.Process.Env...)
	set := map[string]bool{}
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		set[name] = true
	}
	add := func(name, value string) {
		if !set[name] {
			env = append(env, name+"="+value)
		}
	}
	add("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	if cpus := spec.CPUs(); cpus > 0 && (spec.ThreadHints == nil || *spec.ThreadHints) {
		n := strconv.Itoa(int(math.Ceil(cpus)))
		for _, v := range threadVars {
			add(v, n)
		}
	}
	return env
}

var capabilities = map[string]uintptr{
	"CAP_CHOWN": 0, "CAP_DAC_OVERRIDE": 1, "CAP_DAC_READ_SEARCH": 2, "CAP_FOWNER": 3,
	"CAP_FSETID": 4, "CAP_KILL": 5, "CAP_SETGID": 6, "CAP_SETUID": 7,
	"CAP_SETPCAP": 8, "CAP_LINUX_IMMUTABLE": 9, "CAP_NET_BIND_SERVICE": 10, "CAP_NET_BROADCAST": 11,
	"CAP_NET_ADMIN": 12, "CAP_NET_RAW": 13, "CAP_IPC_LOCK": 14, "CAP_IPC_OWNER": 15,
	"CAP_SYS_MODULE": 16, "CAP_SYS_RAWIO": 17, "CAP_SYS_CHROOT": 18, "CAP_SYS_PTRACE": 19,
	"CAP_SYS_PACCT": 20, "CAP_SYS_ADMIN": 21, "CAP_SYS_BOOT": 22, "CAP_SYS_NICE": 23,
	"CAP_SYS_RESOURCE": 24, "CAP_SYS_TIME": 25, "CAP_SYS_TTY_CONFIG": 26, "CAP_MKNOD": 27,
	"CAP_LEASE": 28, "CAP_AUDIT_WRITE": 29, "CAP_AUDIT_CONTROL": 30, "CAP_SETFCAP": 31,
	"CAP_MAC_OVERRIDE": 32, "CAP_MAC_ADMIN": 33, "CAP_SYSLOG": 34, "CAP_WAKE_ALARM": 35,
	"CAP_BLOCK_SUSPEND": 36, "CAP_AUDIT_READ": 37, "CAP_PERFMON": 38, "CAP_BPF": 39,
	"CAP_CHECKPOINT_RESTORE": 40,
}

// capabilityMask turns names into the bit set to keep. The default is none.
func capabilityMask(c *config.Capabilities) (uint64, error) {
	var mask uint64
	if c == nil {
		return 0, nil
	}
	for _, name := range c.Bounding {
		n, ok := capabilities[name]
		if !ok {
			return 0, fmt.Errorf("unknown capability %q", name)
		}
		mask |= 1 << n
	}
	return mask, nil
}

func dropPrivileges(spec *config.Spec) error {
	keep, err := capabilityMask(spec.Process.Capabilities)
	if err != nil {
		return err
	}
	// The kernel may know more capabilities than this table, so walk until it
	// says the number is invalid.
	for n := uintptr(0); n < 64; n++ {
		if keep&(1<<n) != 0 {
			continue
		}
		err := unix.Prctl(unix.PR_CAPBSET_DROP, n, 0, 0, 0)
		if errors.Is(err, unix.EINVAL) {
			break
		}
		if err != nil {
			return fmt.Errorf("dropping capability %d: %w", n, err)
		}
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return fmt.Errorf("clearing ambient capabilities: %w", err)
	}
	if u := spec.Process.User; u.UID != 0 || u.GID != 0 {
		if err := syscall.Setgroups(nil); err != nil {
			return fmt.Errorf("setgroups: %w", err)
		}
		if err := syscall.Setgid(int(u.GID)); err != nil {
			return fmt.Errorf("setgid %d: %w", u.GID, err)
		}
		if err := syscall.Setuid(int(u.UID)); err != nil {
			return fmt.Errorf("setuid %d: %w", u.UID, err)
		}
	}
	if spec.Process.User.UID == 0 {
		hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		data := [2]unix.CapUserData{
			{Effective: uint32(keep), Permitted: uint32(keep)},
			{Effective: uint32(keep >> 32), Permitted: uint32(keep >> 32)},
		}
		if err := unix.Capset(&hdr, &data[0]); err != nil {
			return fmt.Errorf("capset: %w", err)
		}
	}
	if spec.Process.NoNewPrivileges == nil || *spec.Process.NoNewPrivileges {
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			return fmt.Errorf("no_new_privs: %w", err)
		}
	}
	return nil
}
