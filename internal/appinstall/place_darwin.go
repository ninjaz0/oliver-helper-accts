package appinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func appleSilicon() bool {
	n, err := unix.SysctlUint32("hw.optional.arm64")
	return err == nil && n == 1
}

func applicationDirs() []string {
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	return dirs
}

const hdiutil = "/usr/bin/hdiutil"

func attach(ctx context.Context, image, mount string) error {
	// A previous attach may have left an empty directory. Never follow a link.
	if st, err := os.Lstat(mount); err == nil {
		if !st.IsDir() {
			return os.ErrExist
		}
		files, err := os.ReadDir(mount)
		if err != nil {
			return err
		}
		if len(files) != 0 {
			return os.ErrExist
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return exec.CommandContext(ctx, hdiutil, "attach", "-nobrowse", "-readonly", "-noautoopen",
		"-mountpoint", mount, image).Run()
}

func checkImage(ctx context.Context, image string) error {
	return exec.CommandContext(ctx, hdiutil, "verify", image).Run()
}

func detach(ctx context.Context, mount string, force bool) error {
	st, err := os.Lstat(mount)
	if errors.Is(err, os.ErrNotExist) || err == nil && !st.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	// An ordinary folder belongs to the enclosing volume. Never eject that.
	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil {
		return err
	}
	if !sameFile(mount, unix.ByteSliceToString(fs.Mntonname[:])) {
		return nil
	}
	args := []string{"detach", mount}
	if force {
		args = append(args, "-force")
	}
	return exec.CommandContext(ctx, hdiutil, args...).Run()
}

func copyApp(ctx context.Context, src, dst string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/ditto", src, dst)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		switch {
		case strings.Contains(string(out), "No space left on device"):
			return syscall.ENOSPC
		case strings.Contains(string(out), "Disk quota exceeded"):
			return syscall.EDQUOT
		}
	}
	return err
}

func renameExclusive(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
