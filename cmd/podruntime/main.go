//go:build linux

// Command podruntime runs one model-serving process as an isolated pod.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/NehaSama4833/podruntime/internal/config"
	"github.com/NehaSama4833/podruntime/internal/pod"
)

const usage = `usage:
  podruntime run [--id NAME] [--report FILE] [--grace 10s] BUNDLE
  podruntime spec               print an example config.json

BUNDLE is a directory holding config.json and, usually, rootfs/.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case pod.InitArg:
		os.Exit(pod.Init())
	case pod.ExecArg:
		os.Exit(pod.Exec())
	case "run":
		os.Exit(run(os.Args[2:]))
	case "spec":
		fmt.Println(example)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	id := fs.String("id", "", "pod name, used for the cgroup (default random)")
	report := fs.String("report", "", "write a JSON report here when the pod exits")
	grace := fs.Duration("grace", 10*time.Second, "time between SIGTERM and SIGKILL")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	spec, err := config.Load(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "podruntime:", err)
		return pod.ExitRuntime
	}
	rep, err := pod.Run(spec, pod.Options{ID: *id, Grace: *grace})
	if err != nil {
		if rep.Error == "" {
			rep.Error = err.Error()
		}
		fmt.Fprintln(os.Stderr, "podruntime:", err)
	}
	if rep.OOMKilled {
		fmt.Fprintf(os.Stderr, "podruntime: pod %s was OOM-killed at its %d byte limit\n", rep.ID, rep.Limits.Memory.Limit)
	}
	if *report != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*report, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "podruntime:", err)
			return pod.ExitRuntime
		}
	}
	return rep.ExitCode
}

const example = `{
  "process": {"args": ["/bin/modelserver", "serve", "-weights", "/models/model.bin", "-socket", "/run/pod/model.sock"]},
  "root": {"path": "rootfs", "readonly": true},
  "hostname": "model-pod",
  "mounts": [
    {"destination": "/models", "source": "models", "options": ["ro"]},
    {"destination": "/run/pod", "source": "sock"}
  ],
  "linux": {
    "namespaces": [{"type": "pid"}, {"type": "mount"}, {"type": "uts"}, {"type": "ipc"}, {"type": "network"}, {"type": "cgroup"}],
    "resources": {"memory": {"limit": 268435456}, "cpu": {"quota": 100000, "period": 100000}, "pids": {"limit": 128}}
  }
}`
