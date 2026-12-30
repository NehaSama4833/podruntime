//go:build linux

// Command probe runs inside a pod and reports what it can see and do.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type info struct {
	Hostname   string            `json:"hostname"`
	PID        int               `json:"pid"`
	PPID       int               `json:"ppid"`
	UID        int               `json:"uid"`
	GID        int               `json:"gid"`
	Cwd        string            `json:"cwd"`
	Status     map[string]string `json:"status"`
	Processes  []int             `json:"processes"`
	Interfaces []string          `json:"interfaces"`
	FDs        map[string]string `json:"fds"`
	Cgroup     string            `json:"cgroup"`
	Env        []string          `json:"env"`
}

func collect() info {
	i := info{PID: os.Getpid(), PPID: os.Getppid(), UID: os.Getuid(), GID: os.Getgid(), Status: map[string]string{}, FDs: map[string]string{}, Env: os.Environ()}
	i.Hostname, _ = os.Hostname()
	i.Cwd, _ = os.Getwd()
	status, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(status), "\n") {
		k, v, _ := strings.Cut(l, ":")
		switch k {
		case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs":
			i.Status[k] = strings.TrimSpace(v)
		}
	}
	procs, _ := os.ReadDir("/proc")
	for _, p := range procs {
		if n, err := strconv.Atoi(p.Name()); err == nil {
			i.Processes = append(i.Processes, n)
		}
	}
	sort.Ints(i.Processes)
	ifaces, _ := net.Interfaces()
	for _, f := range ifaces {
		name := f.Name
		if f.Flags&net.FlagUp != 0 {
			name += ":up"
		}
		i.Interfaces = append(i.Interfaces, name)
	}
	// Ask about each number rather than listing /proc/self/fd, which would
	// include the descriptor used to list it.
	for fd := 0; fd < 1024; fd++ {
		if to, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd)); err == nil {
			i.FDs[strconv.Itoa(fd)] = to
		}
	}
	cg, _ := os.ReadFile("/proc/self/cgroup")
	i.Cgroup = strings.TrimSpace(string(cg))
	return i
}

func say(err error) {
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("ok")
}

func arg(n int) string {
	if len(os.Args) > n {
		return os.Args[n]
	}
	return ""
}

func num(n int) int {
	v, _ := strconv.Atoi(arg(n))
	return v
}

var sink []byte

func main() {
	switch arg(1) {
	case "info":
		json.NewEncoder(os.Stdout).Encode(collect())
	case "open-write": // opens for writing and writes nothing
		f, err := os.OpenFile(arg(2), os.O_WRONLY, 0)
		if err == nil {
			f.Close()
		}
		say(err)
	case "write":
		say(os.WriteFile(arg(2), []byte(arg(3)), 0o644))
	case "read":
		b, err := os.ReadFile(arg(2))
		if err != nil {
			say(err)
			return
		}
		fmt.Printf("content(%d): %s\n", len(b), b[:min(len(b), 64)])
	case "alloc":
		sink = make([]byte, num(2)<<20)
		for i := 0; i < len(sink); i += 4096 {
			sink[i] = 1
		}
		fmt.Println("allocated")
	case "spin": // spin SECONDS THREADS
		runtime.GOMAXPROCS(num(3))
		end := time.Now().Add(time.Duration(num(2)) * time.Second)
		done := make(chan struct{})
		for i := 0; i < num(3); i++ {
			go func() {
				for time.Now().Before(end) {
				}
				done <- struct{}{}
			}()
		}
		for i := 0; i < num(3); i++ {
			<-done
		}
		fmt.Println("spun")
	case "fork": // start up to N sleeping children and count them
		var started []*exec.Cmd
		var first error
		for i := 0; i < num(2); i++ {
			c := exec.Command("/proc/self/exe", "sleep", "30")
			c.Env = []string{"GOMAXPROCS=1"}
			if err := c.Start(); err != nil {
				first = err
				break
			}
			started = append(started, c)
		}
		fmt.Printf("started=%d error=%v\n", len(started), first != nil)
		for _, c := range started {
			c.Process.Kill()
		}
	case "sleep":
		time.Sleep(time.Duration(num(2)) * time.Second)
	case "trap": // exit 42 on SIGTERM
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		fmt.Println("ready")
		<-ch
		os.Exit(42)
	case "ignore": // ignore SIGTERM
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Minute)
	case "exit":
		os.Exit(num(2))
	case "chroot-escape": // the classic escape: chroot again, then walk up
		runtime.LockOSThread()
		if err := os.MkdirAll("/tmp/jail", 0o755); err != nil {
			say(err)
			return
		}
		if err := syscall.Chroot("/tmp/jail"); err != nil {
			say(err)
			return
		}
		for i := 0; i < 64; i++ {
			syscall.Chdir("..")
		}
		if err := syscall.Chroot("."); err != nil {
			say(err)
			return
		}
		b, err := os.ReadFile(arg(2))
		if err != nil {
			say(err)
			return
		}
		fmt.Printf("content(%d): %s\n", len(b), b)
	default:
		fmt.Fprintln(os.Stderr, "probe: unknown command")
		os.Exit(2)
	}
}
