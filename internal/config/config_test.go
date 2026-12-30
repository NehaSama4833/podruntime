package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimal = `{
  "process": {"args": ["/bin/server"]},
  "root": {"path": "rootfs"},
  "linux": {"namespaces": [{"type": "pid"}, {"type": "mount"}]}
}`

// with replaces one piece of the minimal config.
func with(old, new string) []byte {
	return []byte(strings.Replace(minimal, old, new, 1))
}

func TestDefaults(t *testing.T) {
	s, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if s.RootMode != RootPivot || s.Process.Cwd != "/" || s.CPUs() != 0 {
		t.Errorf("%+v", s)
	}
}

func TestCPUDefaultsToA100msPeriod(t *testing.T) {
	s, err := Parse(with(`"linux": {`, `"linux": {"resources": {"cpu": {"quota": 25000}}, `))
	if err != nil {
		t.Fatal(err)
	}
	if s.Linux.Resources.CPU.Period != 100000 || s.CPUs() != 0.25 {
		t.Errorf("period %d cpus %v", s.Linux.Resources.CPU.Period, s.CPUs())
	}
}

func TestRejected(t *testing.T) {
	res := func(r string) []byte { return with(`"linux": {`, `"linux": {"resources": `+r+`, `) }
	mount := func(m string) []byte { return with(`"root"`, `"mounts": [`+m+`], "root"`) }
	cases := map[string]struct {
		raw  []byte
		want string
	}{
		"unimplemented field":   {with(`"linux": {`, `"linux": {"seccomp": {}, `), "unknown field"},
		"unimplemented process": {with(`"args"`, `"apparmorProfile": "x", "args"`), "unknown field"},
		"trailing data":         {[]byte(minimal + "{}"), "trailing data"},
		"no args":               {with(`["/bin/server"]`, `[]`), "empty"},
		"relative command":      {with(`/bin/server`, `server`), "absolute"},
		"bad env":               {with(`"args"`, `"env": ["NOVALUE"], "args"`), "KEY=VALUE"},
		"no pid namespace":      {with(`{"type": "pid"}, `, ``), "pid and mount"},
		"no mount namespace":    {with(`, {"type": "mount"}`, ``), "pid and mount"},
		"user namespace":        {with(`{"type": "pid"}`, `{"type": "pid"}, {"type": "user"}`), "not supported"},
		"duplicate namespace":   {with(`{"type": "pid"}`, `{"type": "pid"}, {"type": "pid"}`), "twice"},
		"hostname without uts":  {with(`"root"`, `"hostname": "x", "root"`), "uts"},
		"caps for non-root":     {with(`"args"`, `"user": {"uid": 1, "gid": 1}, "capabilities": {"bounding": ["CAP_KILL"]}, "args"`), "uid 0"},
		"root mode":             {with(`"root"`, `"rootMode": "none", "root"`), "rootMode"},
		"mount over /":          {mount(`{"destination": "/", "source": "x"}`), "below /"},
		"mount with ..":         {mount(`{"destination": "/a/../../etc", "source": "x"}`), "clean"},
		"mount over /proc":      {mount(`{"destination": "/proc/sys", "source": "x"}`), "managed"},
		"mount option":          {mount(`{"destination": "/a", "source": "x", "options": ["exec"]}`), "not supported"},
		"tiny memory":           {res(`{"memory": {"limit": 1024}}`), "minimum"},
		"swap below memory":     {res(`{"memory": {"limit": 67108864, "swap": 1}}`), "cannot be below"},
		"tiny quota":            {res(`{"cpu": {"quota": 10}}`), "at least 1000"},
		"huge period":           {res(`{"cpu": {"quota": 1000, "period": 2000000}}`), "between"},
		"too few pids":          {res(`{"pids": {"limit": 8}}`), "at least"},
	}
	for name, c := range cases {
		if _, err := Parse(c.raw); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, c.want)
		}
	}
}

func TestLoadResolvesHostPathsAgainstTheBundle(t *testing.T) {
	dir := t.TempDir()
	raw := with(`"root"`, `"mounts": [{"destination": "/m", "source": "models"}, {"destination": "/n", "source": "/abs"}], "root"`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Root.Path != filepath.Join(dir, "rootfs") || s.Mounts[0].Source != filepath.Join(dir, "models") || s.Mounts[1].Source != "/abs" {
		t.Errorf("%+v %+v", s.Root, s.Mounts)
	}
}
