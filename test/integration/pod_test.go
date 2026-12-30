//go:build integration && linux

// These tests start real pods, so they need root. The cgroup tests also need a
// cgroup v2 host; with PODRUNTIME_REQUIRE_CGROUP=1 they fail instead of skipping.
//
//	PODRUNTIME_BIN, PROBE_BIN, SERVER_BIN and LOADGEN_BIN point at static builds.
package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NehaSama4833/podruntime/internal/cgroup"
	"github.com/NehaSama4833/podruntime/internal/config"
	"github.com/NehaSama4833/podruntime/internal/pod"
)

func env(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set", name)
	}
	return v
}

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, mode); err != nil {
		t.Fatal(err)
	}
}

// bundle makes a bundle directory with probe and modelserver in its rootfs.
func bundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"rootfs/bin", "rootfs/data", "shared"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(t, env(t, "PROBE_BIN"), filepath.Join(dir, "rootfs/bin/probe"), 0o755)
	copyFile(t, env(t, "SERVER_BIN"), filepath.Join(dir, "rootfs/bin/modelserver"), 0o755)
	return dir
}

func spec(args ...string) *config.Spec {
	s := &config.Spec{
		Process:  config.Process{Args: append([]string{"/bin/probe"}, args...)},
		Root:     config.Root{Path: "rootfs"},
		Hostname: "model-pod",
	}
	for _, ns := range []string{"pid", "mount", "uts", "ipc", "network", "cgroup"} {
		s.Linux.Namespaces = append(s.Linux.Namespaces, config.Namespace{Type: ns})
	}
	return s
}

func writeSpec(t *testing.T, dir string, s *config.Spec) {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

type outcome struct {
	stdout, stderr string
	code           int
	report         pod.Report
}

func command(t *testing.T, dir string, flags ...string) *exec.Cmd {
	t.Helper()
	args := append([]string{"run", "--report", filepath.Join(dir, "report.json")}, flags...)
	return exec.Command(env(t, "PODRUNTIME_BIN"), append(args, dir)...)
}

func finish(t *testing.T, dir string, cmd *exec.Cmd, out, errOut *strings.Builder) outcome {
	t.Helper()
	err := cmd.Wait()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	o := outcome{stdout: out.String(), stderr: errOut.String(), code: cmd.ProcessState.ExitCode()}
	if b, err := os.ReadFile(filepath.Join(dir, "report.json")); err == nil {
		if err := json.Unmarshal(b, &o.report); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func run(t *testing.T, dir string, s *config.Spec) outcome {
	t.Helper()
	writeSpec(t, dir, s)
	cmd := command(t, dir)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return finish(t, dir, cmd, &out, &errOut)
}

type probeInfo struct {
	Hostname   string            `json:"hostname"`
	PID        int               `json:"pid"`
	PPID       int               `json:"ppid"`
	UID        int               `json:"uid"`
	GID        int               `json:"gid"`
	Status     map[string]string `json:"status"`
	Processes  []int             `json:"processes"`
	Interfaces []string          `json:"interfaces"`
	FDs        map[string]string `json:"fds"`
	Cgroup     string            `json:"cgroup"`
	Env        []string          `json:"env"`
}

func info(t *testing.T, o outcome) probeInfo {
	t.Helper()
	var i probeInfo
	if err := json.Unmarshal([]byte(o.stdout), &i); err != nil {
		t.Fatalf("probe info: %v\nexit %d\nstdout %s\nstderr %s", err, o.code, o.stdout, o.stderr)
	}
	return i
}

func wantOutput(t *testing.T, o outcome, sub string) {
	t.Helper()
	if !strings.Contains(o.stdout, sub) {
		t.Errorf("stdout %q does not contain %q (exit %d, stderr %q)", o.stdout, sub, o.code, o.stderr)
	}
}

func TestNamespaces(t *testing.T) {
	host, _ := os.Hostname()
	i := info(t, run(t, bundle(t), spec("info")))
	if i.Hostname != "model-pod" {
		t.Errorf("hostname %q", i.Hostname)
	}
	if now, _ := os.Hostname(); now != host {
		t.Errorf("host was renamed from %q to %q", host, now)
	}
	if i.PPID != 1 || !slices.Equal(i.Processes, []int{1, i.PID}) {
		t.Errorf("pid %d ppid %d, visible processes %v", i.PID, i.PPID, i.Processes)
	}
	if !slices.Equal(i.Interfaces, []string{"lo:up"}) {
		t.Errorf("interfaces %v", i.Interfaces)
	}
}

func TestNoCapabilitiesByDefault(t *testing.T) {
	i := info(t, run(t, bundle(t), spec("info")))
	for _, k := range []string{"CapPrm", "CapEff", "CapBnd", "CapInh", "CapAmb"} {
		if i.Status[k] != "0000000000000000" {
			t.Errorf("%s = %s", k, i.Status[k])
		}
	}
	if i.Status["NoNewPrivs"] != "1" {
		t.Errorf("NoNewPrivs = %s", i.Status["NoNewPrivs"])
	}
}

func TestKeptCapability(t *testing.T) {
	s := spec("info")
	s.Process.Capabilities = &config.Capabilities{Bounding: []string{"CAP_NET_BIND_SERVICE"}}
	i := info(t, run(t, bundle(t), s))
	for _, k := range []string{"CapPrm", "CapEff", "CapBnd"} {
		if i.Status[k] != "0000000000000400" {
			t.Errorf("%s = %s", k, i.Status[k])
		}
	}
}

func TestNonRootUser(t *testing.T) {
	s := spec("info")
	s.Process.User = config.User{UID: 1000, GID: 1001}
	i := info(t, run(t, bundle(t), s))
	if i.UID != 1000 || i.GID != 1001 || i.Status["CapEff"] != "0000000000000000" {
		t.Errorf("uid %d gid %d CapEff %s", i.UID, i.GID, i.Status["CapEff"])
	}
}

// A shell that did "9<secret" before starting the runtime must not hand the
// secret to the pod.
func TestInheritedDescriptorsAreClosed(t *testing.T) {
	dir := bundle(t)
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("do not leak"), 0o600)
	f, err := os.Open(secret)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writeSpec(t, dir, spec("info"))
	cmd := command(t, dir)
	cmd.ExtraFiles = []*os.File{f, f, f, f, f, f, f} // fds 3..9, not close-on-exec
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	i := info(t, finish(t, dir, cmd, &out, &errOut))
	for fd, to := range i.FDs {
		if strings.Contains(to, "secret") {
			t.Errorf("fd %s leaked: %s", fd, to)
		}
		// 0-2 are the standard streams. Go's runtime opens its own poller
		// descriptors in probe, which show up as anon_inode.
		if fd != "0" && fd != "1" && fd != "2" && !strings.HasPrefix(to, "anon_inode:") {
			t.Errorf("unexpected fd %s -> %s", fd, to)
		}
	}
}

func TestHostFilesAreInvisible(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "canary")
	os.WriteFile(canary, []byte("host-only"), 0o644)
	o := run(t, bundle(t), spec("read", canary))
	wantOutput(t, o, "no such file or directory")
}

// The reason for pivot_root: a process with CAP_SYS_CHROOT walks straight out of
// a chroot, but after pivot_root there is nothing left to walk to.
func TestChrootEscape(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "canary")
	os.WriteFile(canary, []byte("host-only"), 0o644)
	for mode, want := range map[string]string{config.RootChrootUnsafe: "host-only", config.RootPivot: "no such file or directory"} {
		s := spec("chroot-escape", canary)
		s.RootMode = mode
		s.Process.Capabilities = &config.Capabilities{Bounding: []string{"CAP_SYS_CHROOT"}}
		o := run(t, bundle(t), s)
		t.Logf("rootMode=%s: %s", mode, strings.TrimSpace(o.stdout))
		wantOutput(t, o, want)
	}
}

func TestEscapeNeedsTheCapability(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "canary")
	os.WriteFile(canary, []byte("host-only"), 0o644)
	s := spec("chroot-escape", canary)
	s.RootMode = config.RootChrootUnsafe
	wantOutput(t, run(t, bundle(t), s), "operation not permitted")
}

// Each of these files is writable by uid 0 with no capabilities at all unless
// the mount is read-only. Opening without writing is enough to check.
func TestProcIsProtected(t *testing.T) {
	for _, p := range []string{"/proc/sys/vm/swappiness", "/proc/sys/kernel/core_pattern", "/proc/sysrq-trigger"} {
		if _, err := os.Stat(p); err != nil {
			t.Logf("skipping %s: %v", p, err)
			continue
		}
		wantOutput(t, run(t, bundle(t), spec("open-write", p)), "read-only file system")
	}
	if _, err := os.Stat("/proc/kcore"); err == nil {
		wantOutput(t, run(t, bundle(t), spec("read", "/proc/kcore")), "content(0)")
	}
}

func TestProcOfPID1IsClosed(t *testing.T) {
	for _, p := range []string{"/proc/1/environ", "/proc/1/exe"} {
		wantOutput(t, run(t, bundle(t), spec("read", p)), "permission denied")
	}
}

func TestReadonlyRootfs(t *testing.T) {
	s := spec("write", "/data/x", "hi")
	s.Root.Readonly = true
	wantOutput(t, run(t, bundle(t), s), "read-only file system")
	s = spec("write", "/tmp/x", "hi")
	s.Root.Readonly = true
	wantOutput(t, run(t, bundle(t), s), "ok")
}

func TestBindMounts(t *testing.T) {
	dir := bundle(t)
	s := spec("write", "/shared/out", "from the pod")
	s.Mounts = []config.Mount{{Destination: "/shared", Source: "shared"}}
	wantOutput(t, run(t, dir, s), "ok")
	if b, _ := os.ReadFile(filepath.Join(dir, "shared/out")); string(b) != "from the pod" {
		t.Errorf("host sees %q", b)
	}
	s.Mounts[0].Options = []string{"ro"}
	wantOutput(t, run(t, dir, s), "read-only file system")
}

// A rootfs is untrusted input. A symlink at a mount destination would otherwise
// put the mount somewhere on the host.
func TestSymlinkDestinationRefused(t *testing.T) {
	dir := bundle(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "rootfs/shared")); err != nil {
		t.Fatal(err)
	}
	s := spec("write", "/shared/out", "x")
	s.Mounts = []config.Mount{{Destination: "/shared", Source: "shared"}}
	o := run(t, dir, s)
	if o.code != pod.ExitRuntime || !strings.Contains(o.report.Error, "symlink") {
		t.Errorf("exit %d, error %q", o.code, o.report.Error)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("something was written outside the rootfs: %v", entries)
	}
}

func TestExitCodes(t *testing.T) {
	if o := run(t, bundle(t), spec("exit", "7")); o.code != 7 || o.report.ExitCode != 7 {
		t.Errorf("exit %d, report %d", o.code, o.report.ExitCode)
	}
	s := spec()
	s.Process.Args = []string{"/bin/missing"}
	if o := run(t, bundle(t), s); o.code != pod.ExitNotFound {
		t.Errorf("missing binary: exit %d (%s)", o.code, o.stderr)
	}
	dir := bundle(t)
	os.WriteFile(filepath.Join(dir, "rootfs/bin/notexec"), []byte("x"), 0o644)
	s.Process.Args = []string{"/bin/notexec"}
	if o := run(t, dir, s); o.code != pod.ExitNoExec {
		t.Errorf("non-executable: exit %d (%s)", o.code, o.stderr)
	}
}

// start runs a pod in the background and waits for it to print "ready".
func start(t *testing.T, dir string, s *config.Spec, flags ...string) (*exec.Cmd, *strings.Builder, *strings.Builder) {
	t.Helper()
	writeSpec(t, dir, s)
	cmd := command(t, dir, flags...)
	out, errOut := &strings.Builder{}, &strings.Builder{}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("pod did not get ready: %q %v %s", line, err, errOut)
	}
	out.WriteString(line)
	go io.Copy(io.Discard, pipe)
	return cmd, out, errOut
}

func TestSIGTERMReachesTheWorkload(t *testing.T) {
	dir := bundle(t)
	cmd, out, errOut := start(t, dir, spec("trap"))
	cmd.Process.Signal(syscall.SIGTERM)
	if o := finish(t, dir, cmd, out, errOut); o.code != 42 {
		t.Errorf("exit %d, want 42", o.code)
	}
}

func TestGracePeriodEndsInSIGKILL(t *testing.T) {
	dir := bundle(t)
	cmd, out, errOut := start(t, dir, spec("ignore"), "--grace", "1s")
	begin := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	o := finish(t, dir, cmd, out, errOut)
	took := time.Since(begin)
	if o.code != 137 || took < time.Second || took > 15*time.Second {
		t.Errorf("exit %d after %s", o.code, took)
	}
}

// alive reports whether any process has marker among its arguments.
func alive(marker string) bool {
	paths, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range paths {
		b, _ := os.ReadFile(p)
		if slices.Contains(strings.Split(string(b), "\x00"), marker) {
			return true
		}
	}
	return false
}

func TestKillingTheRuntimeKillsThePod(t *testing.T) {
	dir := bundle(t)
	marker := fmt.Sprintf("marker-%d", os.Getpid())
	s := spec("trap", marker)
	cmd, _, _ := start(t, dir, s)
	if !alive(marker) {
		t.Fatal("cannot see the workload from the host")
	}
	cmd.Process.Kill()
	cmd.Wait()
	for i := 0; alive(marker); i++ {
		if i > 500 {
			t.Fatal("the workload outlived the runtime")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The real use: a model server with no network, reachable only through a socket
// in a directory the host chose to share.
func TestModelServerPod(t *testing.T) {
	dir := bundle(t)
	os.MkdirAll(filepath.Join(dir, "models"), 0o755)
	gen := exec.Command(env(t, "SERVER_BIN"), "gen", "-dim", "64", "-layers", "2", "-out", filepath.Join(dir, "models/model.bin"))
	if b, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	s := spec()
	s.Root.Readonly = true
	s.Process.Args = []string{"/bin/modelserver", "serve"}
	s.Mounts = []config.Mount{{Destination: "/models", Source: "models", Options: []string{"ro"}}, {Destination: "/run/pod", Source: "shared"}}
	// The read-only remount of / comes after the mount points are made.
	writeSpec(t, dir, s)
	cmd := command(t, dir)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reply, err := exec.Command(env(t, "LOADGEN_BIN"), "-socket", filepath.Join(dir, "shared/model.sock"), "-once", "-wait", "30s").CombinedOutput()
	cmd.Process.Signal(syscall.SIGTERM)
	o := finish(t, dir, cmd, &out, &errOut)
	if err != nil || !strings.Contains(string(reply), `"argmax"`) {
		t.Fatalf("no answer from the pod: %v %s\npod stderr: %s", err, reply, o.stderr)
	}
	t.Logf("reply: %s", strings.TrimSpace(string(reply)))
	if o.code != 0 {
		t.Errorf("exit %d after SIGTERM: %s", o.code, o.stderr)
	}
}

func TestThreadHints(t *testing.T) {
	needCgroup(t)
	s := spec("info")
	s.Linux.Resources = &config.Resources{CPU: &config.CPU{Quota: 150000}}
	s.Process.Env = []string{"OMP_NUM_THREADS=7"}
	i := info(t, run(t, bundle(t), s))
	for _, want := range []string{"GOMAXPROCS=2", "OMP_NUM_THREADS=7"} {
		if !slices.Contains(i.Env, want) {
			t.Errorf("env %v lacks %s", i.Env, want)
		}
	}
}

func needCgroup(t *testing.T) string {
	t.Helper()
	skip := t.Skipf
	if os.Getenv("PODRUNTIME_REQUIRE_CGROUP") == "1" {
		skip = t.Fatalf
	}
	root, err := cgroup.Find("/proc/self/mountinfo")
	if err != nil {
		skip("no cgroup v2: %v", err)
	}
	have, _ := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	for _, c := range []string{"cpu", "memory", "pids"} {
		if !slices.Contains(strings.Fields(string(have)), c) {
			skip("controller %s is not on cgroup v2 here", c)
		}
	}
	return root
}

func memory(mb int64) *config.Resources {
	return &config.Resources{Memory: &config.Memory{Limit: mb << 20}}
}

func TestCgroupNamespaceHidesTheHostPath(t *testing.T) {
	needCgroup(t)
	s := spec("info")
	s.Linux.Resources = memory(64)
	if i := info(t, run(t, bundle(t), s)); i.Cgroup != "0::/" {
		t.Errorf("/proc/self/cgroup = %q", i.Cgroup)
	}
}

func TestMemoryLimitKillsThePod(t *testing.T) {
	needCgroup(t)
	s := spec("alloc", "200")
	s.Linux.Resources = memory(64)
	o := run(t, bundle(t), s)
	if o.code != 137 || !o.report.OOMKilled || o.report.Usage == nil {
		t.Fatalf("exit %d, report %+v, stderr %s", o.code, o.report, o.stderr)
	}
	// The kernel documents that usage "may go over the limit temporarily"
	// (cgroup-v2.rst, memory.max), and on this kernel memory.peak does, by a
	// page or so while the dying pod is charged. So allow a little.
	peak := o.report.Usage.MemoryPeak
	t.Logf("limit %d, memory.peak %d (%+d bytes)", 64<<20, peak, peak-64<<20)
	if peak > 65<<20 {
		t.Errorf("peak %d is far above the limit", peak)
	}
	if strings.Contains(o.stdout, "allocated") {
		t.Error("the allocation should not have finished")
	}
}

func TestMemoryWithinTheLimit(t *testing.T) {
	needCgroup(t)
	s := spec("alloc", "40")
	s.Linux.Resources = memory(128)
	o := run(t, bundle(t), s)
	if o.code != 0 || o.report.OOMKilled || o.report.Usage.MemoryPeak < 40<<20 {
		t.Errorf("exit %d, report %+v", o.code, o.report)
	}
}

func TestCPULimitThrottles(t *testing.T) {
	needCgroup(t)
	s := spec("spin", "3", "2")
	s.Linux.Resources = &config.Resources{CPU: &config.CPU{Quota: 50000}}
	o := run(t, bundle(t), s)
	u := o.report.Usage
	if o.code != 0 || u == nil {
		t.Fatalf("exit %d %s", o.code, o.stderr)
	}
	got := float64(u.CPUUsageUsec) / 1e3 / o.report.WallMillis
	t.Logf("2 busy threads, limit 0.5 CPU: used %.2f CPUs, throttled in %d of %d periods", got, u.Throttled, u.Periods)
	if got > 0.65 || u.Throttled == 0 {
		t.Errorf("limit not enforced: %.2f CPUs", got)
	}
}

func TestPidsLimit(t *testing.T) {
	needCgroup(t)
	s := spec("fork", "200")
	s.Linux.Resources = &config.Resources{Pids: &config.Pids{Limit: 64}}
	o := run(t, bundle(t), s)
	t.Logf("limit 64 tasks: %s, limit hit %d times", strings.TrimSpace(o.stdout), o.report.Usage.PidsMaxRefused)
	wantOutput(t, o, "error=true")
	if o.report.Usage.PidsMaxRefused == 0 {
		t.Error("pids.events records no refusal")
	}
}

func TestCgroupIsRemoved(t *testing.T) {
	root := needCgroup(t)
	dir := bundle(t)
	s := spec("fork", "3")
	s.Linux.Resources = memory(64)
	writeSpec(t, dir, s)
	if b, err := command(t, dir, "--id", "cleanup-check").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if _, err := os.Stat(filepath.Join(root, cgroup.Parent, "cleanup-check")); !os.IsNotExist(err) {
		t.Errorf("cgroup still there: %v", err)
	}
}

// The floors are measured, not derived, so check them on every kernel tested.
func TestSmallestAllowedLimitsStart(t *testing.T) {
	needCgroup(t)
	s := spec("exit", "0")
	s.Linux.Resources = &config.Resources{Memory: &config.Memory{Limit: config.MinMemory}, Pids: &config.Pids{Limit: config.MinPids}}
	dir := bundle(t)
	for i := 0; i < 10; i++ {
		if o := run(t, dir, s); o.code != 0 {
			t.Fatalf("try %d: exit %d, %s", i, o.code, o.stderr)
		}
	}
}
