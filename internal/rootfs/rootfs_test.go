//go:build linux

package rootfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTargetCreatesWhatIsMissing(t *testing.T) {
	root := t.TempDir()
	d, err := Target(root, "/run/pod", true)
	if err != nil || d != filepath.Join(root, "run/pod") {
		t.Fatal(d, err)
	}
	if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
		t.Error("no directory", err)
	}
	f, err := Target(root, "/etc/model.json", false)
	if fi, serr := os.Stat(f); err != nil || serr != nil || !fi.Mode().IsRegular() {
		t.Error("no file", err, serr)
	}
}

func TestTargetRefusesSymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.Symlink(outside, filepath.Join(root, "abs"))
	os.Symlink("../../..", filepath.Join(root, "up"))
	os.MkdirAll(filepath.Join(root, "a"), 0o755)
	os.Symlink(outside, filepath.Join(root, "a/last"))
	for _, dest := range []string{"/abs/x", "/up/etc", "/a/last"} {
		if _, err := Target(root, dest, true); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("%s: %v", dest, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("wrote outside the root", entries)
	}
}

func TestTargetCleansDotDot(t *testing.T) {
	root := t.TempDir()
	got, err := Target(root, "/../../escape", true)
	if err != nil || got != filepath.Join(root, "escape") {
		t.Error(got, err)
	}
}

func TestTargetTypeMismatch(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "file"), nil, 0o644)
	if _, err := Target(root, "/file", true); err == nil {
		t.Error("a directory cannot be mounted on a file")
	}
	if _, err := Target(root, "/file/below", true); err == nil {
		t.Error("cannot walk through a file")
	}
}
