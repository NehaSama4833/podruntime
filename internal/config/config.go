// Package config reads a bundle's config.json.
//
// The field names follow the OCI runtime spec where the meaning is the same, but
// this is a small subset and it is not a compliant implementation. Unknown
// fields are an error: silently ignoring, say, a seccomp block would run the pod
// with less isolation than its author asked for.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	RootPivot        = "pivot"
	RootChrootUnsafe = "chroot-unsafe"

	DefaultCPUPeriod = 100000
)

type Spec struct {
	OCIVersion string  `json:"ociVersion,omitempty"`
	Process    Process `json:"process"`
	Root       Root    `json:"root"`
	Hostname   string  `json:"hostname,omitempty"`
	Mounts     []Mount `json:"mounts,omitempty"`
	Linux      Linux   `json:"linux"`

	// RootMode and ThreadHints are podruntime extensions, not OCI fields.
	RootMode    string `json:"rootMode,omitempty"`
	ThreadHints *bool  `json:"threadHints,omitempty"`
}

type Process struct {
	Args            []string      `json:"args"`
	Env             []string      `json:"env,omitempty"`
	Cwd             string        `json:"cwd,omitempty"`
	User            User          `json:"user,omitempty"`
	Capabilities    *Capabilities `json:"capabilities,omitempty"`
	NoNewPrivileges *bool         `json:"noNewPrivileges,omitempty"`
}

type User struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

type Capabilities struct {
	Bounding []string `json:"bounding"`
}

type Root struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly,omitempty"`
}

// Mount is a bind mount from the host into the pod.
type Mount struct {
	Destination string   `json:"destination"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

func (m Mount) Readonly() bool {
	for _, o := range m.Options {
		if o == "ro" {
			return true
		}
	}
	return false
}

type Linux struct {
	Namespaces []Namespace `json:"namespaces"`
	Resources  *Resources  `json:"resources,omitempty"`
}

type Namespace struct {
	Type string `json:"type"`
}

type Resources struct {
	Memory *Memory `json:"memory,omitempty"`
	CPU    *CPU    `json:"cpu,omitempty"`
	Pids   *Pids   `json:"pids,omitempty"`
}

type Memory struct {
	Limit int64 `json:"limit"`
	// Swap is the limit on memory plus swap, as in OCI. Unset means no swap.
	Swap *int64 `json:"swap,omitempty"`
}

type CPU struct {
	Quota  int64  `json:"quota"`
	Period uint64 `json:"period,omitempty"`
}

type Pids struct {
	Limit int64 `json:"limit"`
}

func (s *Spec) Has(ns string) bool {
	for _, n := range s.Linux.Namespaces {
		if n.Type == ns {
			return true
		}
	}
	return false
}

// CPUs is the CPU limit as a number of cores, or 0 when there is none.
func (s *Spec) CPUs() float64 {
	r := s.Linux.Resources
	if r == nil || r.CPU == nil {
		return 0
	}
	return float64(r.CPU.Quota) / float64(r.CPU.Period)
}

// Load reads bundle/config.json, validates it and makes host paths absolute.
func Load(bundle string) (*Spec, error) {
	bundle, err := filepath.Abs(bundle)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		return nil, err
	}
	s, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(bundle, "config.json"), err)
	}
	s.Root.Path = hostPath(bundle, s.Root.Path)
	for i := range s.Mounts {
		s.Mounts[i].Source = hostPath(bundle, s.Mounts[i].Source)
	}
	return s, nil
}

func hostPath(bundle, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(bundle, p)
}

// Parse decodes and validates a config without touching the filesystem.
func Parse(raw []byte) (*Spec, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var s Spec
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON object")
	}
	if s.RootMode == "" {
		s.RootMode = RootPivot
	}
	if s.Process.Cwd == "" {
		s.Process.Cwd = "/"
	}
	if r := s.Linux.Resources; r != nil && r.CPU != nil && r.CPU.Period == 0 {
		r.CPU.Period = DefaultCPUPeriod
	}
	return &s, s.validate()
}

func (s *Spec) validate() error {
	if len(s.Process.Args) == 0 {
		return errors.New("process.args is empty")
	}
	if !filepath.IsAbs(s.Process.Args[0]) {
		return fmt.Errorf("process.args[0] %q must be an absolute path inside the pod", s.Process.Args[0])
	}
	if !filepath.IsAbs(s.Process.Cwd) {
		return errors.New("process.cwd must be absolute")
	}
	for _, e := range s.Process.Env {
		if !strings.Contains(e, "=") {
			return fmt.Errorf("process.env entry %q is not KEY=VALUE", e)
		}
	}
	if s.Root.Path == "" {
		return errors.New("root.path is empty")
	}
	if s.RootMode != RootPivot && s.RootMode != RootChrootUnsafe {
		return fmt.Errorf("rootMode %q is not %q or %q", s.RootMode, RootPivot, RootChrootUnsafe)
	}
	seen := map[string]bool{}
	for _, n := range s.Linux.Namespaces {
		switch n.Type {
		case "pid", "mount", "uts", "ipc", "network", "cgroup":
		default:
			return fmt.Errorf("namespace type %q is not supported", n.Type)
		}
		if seen[n.Type] {
			return fmt.Errorf("namespace type %q listed twice", n.Type)
		}
		seen[n.Type] = true
	}
	// Without these two, mounting /proc and changing root would act on the host.
	if !seen["pid"] || !seen["mount"] {
		return errors.New("linux.namespaces must include pid and mount")
	}
	if s.Hostname != "" && !seen["uts"] {
		return errors.New("hostname needs the uts namespace, or it would rename the host")
	}
	if c := s.Process.Capabilities; c != nil && len(c.Bounding) > 0 && s.Process.User.UID != 0 {
		return errors.New("capabilities are only supported for uid 0")
	}
	for _, m := range s.Mounts {
		if err := checkDestination(m.Destination); err != nil {
			return err
		}
		if m.Source == "" {
			return fmt.Errorf("mount %s has no source", m.Destination)
		}
		for _, o := range m.Options {
			if o != "ro" && o != "rw" {
				return fmt.Errorf("mount option %q is not supported (ro, rw)", o)
			}
		}
	}
	return validateResources(s.Linux.Resources)
}

func checkDestination(d string) error {
	if !filepath.IsAbs(d) || filepath.Clean(d) != d || d == "/" {
		return fmt.Errorf("mount destination %q must be a clean absolute path below /", d)
	}
	first := strings.SplitN(d[1:], "/", 2)[0]
	if first == "proc" || first == "dev" {
		return fmt.Errorf("mount destination %q: /%s is managed by the runtime", d, first)
	}
	return nil
}

func validateResources(r *Resources) error {
	if r == nil {
		return nil
	}
	if m := r.Memory; m != nil {
		if m.Limit < MinMemory {
			return fmt.Errorf("memory.limit %d is below the %d byte minimum", m.Limit, MinMemory)
		}
		if m.Swap != nil && *m.Swap < m.Limit {
			return errors.New("memory.swap is memory plus swap, so it cannot be below memory.limit")
		}
	}
	if c := r.CPU; c != nil {
		// Limits of the kernel's cpu.max: 1ms..1s period, quota at least 1ms.
		if c.Period < 1000 || c.Period > 1000000 {
			return fmt.Errorf("cpu.period %d must be between 1000 and 1000000 microseconds", c.Period)
		}
		if c.Quota < 1000 {
			return fmt.Errorf("cpu.quota %d must be at least 1000 microseconds", c.Quota)
		}
	}
	if p := r.Pids; p != nil && p.Limit < MinPids {
		return fmt.Errorf("pids.limit must be at least %d: it counts threads, and PID 1 has several", MinPids)
	}
	return nil
}
