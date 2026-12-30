//go:build linux

// Package rootfs builds the pod's filesystem view. Everything here must run
// inside a new mount namespace.
package rootfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/NehaSama4833/podruntime/internal/config"
)

// Target returns root+dest, creating what is missing. It refuses to walk through
// a symlink: the rootfs is untrusted input, and a link there would make a mount
// land somewhere on the host.
func Target(root, dest string, isDir bool) (string, error) {
	parts := strings.Split(strings.TrimPrefix(filepath.Clean("/"+dest), "/"), "/")
	p := root
	for i, part := range parts {
		p = filepath.Join(p, part)
		last := i == len(parts)-1
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if last && !isDir {
				f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL, 0o644)
				if err != nil {
					return "", err
				}
				return p, f.Close()
			}
			if err := os.Mkdir(p, 0o755); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case fi.Mode()&os.ModeSymlink != 0:
			return "", fmt.Errorf("%s is a symlink, refusing to mount through it", p)
		case !last && !fi.IsDir():
			return "", fmt.Errorf("%s is not a directory", p)
		case last && fi.IsDir() != isDir:
			return "", fmt.Errorf("%s: mount source and destination must both be files or both directories", p)
		}
	}
	return p, nil
}

var devices = []string{"null", "zero", "full", "random", "urandom", "tty"}

// procReadonly and procMasked matter because uid 0 can write many of these
// files with no capabilities at all: only the file mode is checked.
var (
	procReadonly = []string{"sys", "sysrq-trigger", "irq", "bus", "fs"}
	procMasked   = []string{"kcore", "keys", "timer_list", "latency_stats"}
)

// Setup mounts everything and changes the root to spec.Root.Path.
func Setup(spec *config.Spec) error {
	root := spec.Root.Path
	// Without this, mounts made here would propagate back to the host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("making mounts private: %w", err)
	}
	// pivot_root requires the new root to be a mount point.
	if err := unix.Mount(root, root, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind mounting rootfs %s: %w", root, err)
	}
	if err := mountProc(root); err != nil {
		return err
	}
	if err := mountDev(root); err != nil {
		return err
	}
	tmp, err := Target(root, "/tmp", true)
	if err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", tmp, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("mounting /tmp: %w", err)
	}
	for _, m := range spec.Mounts {
		if err := bind(root, m); err != nil {
			return err
		}
	}
	if err := changeRoot(root, spec.RootMode); err != nil {
		return err
	}
	if spec.Root.Readonly {
		if err := remountReadonly("/"); err != nil {
			return fmt.Errorf("making / read-only: %w", err)
		}
	}
	return nil
}

func mountProc(root string) error {
	proc, err := Target(root, "/proc", true)
	if err != nil {
		return err
	}
	const flags = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	if err := unix.Mount("proc", proc, "proc", flags, ""); err != nil {
		return fmt.Errorf("mounting /proc: %w", err)
	}
	for _, name := range procReadonly {
		p := filepath.Join(proc, name)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("binding /proc/%s: %w", name, err)
		}
		if err := remountReadonly(p); err != nil {
			return fmt.Errorf("making /proc/%s read-only: %w", name, err)
		}
	}
	for _, name := range procMasked {
		p := filepath.Join(proc, name)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := unix.Mount("/dev/null", p, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("masking /proc/%s: %w", name, err)
		}
	}
	return nil
}

func mountDev(root string) error {
	dev, err := Target(root, "/dev", true)
	if err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", dev, "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "mode=755,size=64k"); err != nil {
		return fmt.Errorf("mounting /dev: %w", err)
	}
	for _, name := range devices {
		src := "/dev/" + name
		if _, err := os.Stat(src); err != nil {
			continue
		}
		dst, err := Target(dev, name, false)
		if err != nil {
			return err
		}
		if err := unix.Mount(src, dst, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("binding %s: %w", src, err)
		}
	}
	for link, to := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if err := os.Symlink(to, filepath.Join(dev, link)); err != nil {
			return err
		}
	}
	return nil
}

func bind(root string, m config.Mount) error {
	fi, err := os.Stat(m.Source)
	if err != nil {
		return fmt.Errorf("mount source: %w", err)
	}
	dst, err := Target(root, m.Destination, fi.IsDir())
	if err != nil {
		return err
	}
	// Not recursive, so that "ro" covers everything that becomes visible.
	if err := unix.Mount(m.Source, dst, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("binding %s on %s: %w", m.Source, m.Destination, err)
	}
	if m.Readonly() {
		if err := remountReadonly(dst); err != nil {
			return fmt.Errorf("making %s read-only: %w", m.Destination, err)
		}
	}
	return nil
}

// remountReadonly keeps the flags the mount already has, as the kernel rejects a
// remount that tries to drop locked ones.
func remountReadonly(target string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return err
	}
	keep := uintptr(st.Flags) & (unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	return unix.Mount("", target, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|keep, "")
}

func changeRoot(root, mode string) error {
	if err := unix.Chdir(root); err != nil {
		return err
	}
	if mode == config.RootChrootUnsafe {
		if err := unix.Chroot("."); err != nil {
			return fmt.Errorf("chroot: %w", err)
		}
		return unix.Chdir("/")
	}
	// pivot_root(".", ".") stacks the old root on the new one, so it can be
	// detached without needing a put_old directory. See pivot_root(2), NOTES.
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root (it cannot work if the host root is an initramfs): %w", err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detaching the old root: %w", err)
	}
	return unix.Chdir("/")
}
