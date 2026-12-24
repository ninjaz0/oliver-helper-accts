package appinstall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	appName = "ChatGPT.app"
	reserve = 200 << 20
)

type placer struct {
	mount      string
	dirs       []string
	uid        int
	attach     func(context.Context, string, string) error
	detach     func(context.Context, string, bool) error
	checkImage func(context.Context, string) error
	verify     func(context.Context, string) error
	free       func(string) (int64, error)
	mkdir      func(string, os.FileMode) error
	copyApp    func(context.Context, string, string) error
	find       func() Found
	rename     func(string, string) error
}

func newPlacer(dir string) *placer {
	return &placer{
		mount: filepath.Join(dir, "mnt"), dirs: applicationDirs(), uid: os.Getuid(),
		attach: attach, detach: detach, checkImage: checkImage, verify: verify,
		free: freeBytes, mkdir: os.Mkdir, copyApp: copyApp, find: Find, rename: renameExclusive,
	}
}

func (m *placer) stage(dir string) string {
	return filepath.Join(dir, fmt.Sprintf(".accts-chatgpt-%d", m.uid))
}

func (m *placer) discard(dir string) {
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return
	}
	p := m.stage(dir)
	if st, err := os.Lstat(p); err == nil && st.IsDir() && ownedBy(st, m.uid) {
		_ = os.RemoveAll(p)
	}
}

func (m *placer) eject() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	normal, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if m.detach(normal, m.mount, false) != nil {
		_ = m.detach(ctx, m.mount, true)
	}
}

// sweep removes leftovers of an interrupted installation at startup.
func (m *placer) sweep() {
	m.eject()
	for _, dir := range m.dirs {
		m.discard(dir)
	}
}

// install installs the application from a downloaded image and returns where it is.
func (m *placer) install(ctx context.Context, image string) (found Found, err error) {
	m.sweep()
	if err := ctx.Err(); err != nil {
		return Found{}, err
	}
	// Even an interrupted attach can leave a mounted image.
	defer m.eject()
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if err := m.attach(ctx, image, m.mount); err != nil {
		if ctx.Err() == nil && !errors.Is(err, errors.ErrUnsupported) && m.checkImage(ctx, image) != nil {
			return Found{}, errBroken
		}
		return Found{}, err
	}

	src := filepath.Join(m.mount, appName)
	if err := m.checkApp(ctx, src); err != nil {
		return Found{}, err
	}
	size, err := appSize(ctx, src)
	if err != nil {
		return Found{}, err
	}
	dir, err := m.prepare(ctx, size+reserve)
	if err != nil {
		return Found{}, err
	}
	defer m.discard(dir)
	tmp := filepath.Join(m.stage(dir), appName)
	if err := ctx.Err(); err != nil {
		return Found{}, err
	}
	if err := m.copyApp(ctx, src, tmp); err != nil {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			copied, _ := appSize(ctx, tmp)
			left, _ := m.free(dir)
			return Found{}, errSpace{max(1, size+reserve-copied-left)}
		}
		return Found{}, err
	}
	if err := m.checkApp(ctx, tmp); err != nil {
		return Found{}, err
	}
	info, _ := readBundle(tmp)
	if err := ctx.Err(); err != nil {
		return Found{}, err
	}
	f := m.find()
	if err := ctx.Err(); err != nil {
		return Found{}, err
	}
	switch f.State {
	case Installed:
		// LaunchServices can also list the copy we are about to move.
		if !sameFile(f.Path, tmp) && !sameFile(f.Path, src) {
			return f, nil
		}
	case Missing:
	default:
		return Found{}, errors.New("cannot tell whether ChatGPT is installed")
	}
	dst := filepath.Join(dir, appName)
	if err := ctx.Err(); err != nil {
		return Found{}, err
	}
	if err := m.rename(tmp, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return Found{}, errTaken
		}
		return Found{}, err
	}
	return Found{State: Installed, Name: "ChatGPT", Version: info.version, Path: dst}, nil
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func (m *placer) checkApp(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !st.IsDir() {
		return errBroken
	}
	if err != nil {
		return err
	}
	return m.verify(ctx, path)
}

// prepare reserves a private directory on the same volume as the destination.
func (m *placer) prepare(ctx context.Context, need int64) (string, error) {
	last := errTaken
	for i, dir := range m.dirs {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := os.Lstat(filepath.Join(dir, appName)); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			last = err
			continue
		}
		st, err := os.Lstat(dir)
		if i > 0 && errors.Is(err, os.ErrNotExist) {
			err = m.mkdir(dir, 0755)
		} else if err == nil && !st.IsDir() {
			err = syscall.ENOTDIR
		}
		if err != nil {
			last = err
			continue
		}
		left, err := m.free(dir)
		if err != nil {
			last = err
			continue
		}
		if left < need {
			return "", errSpace{need - left}
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := m.mkdir(m.stage(dir), 0700); err != nil {
			if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
				return "", errSpace{need}
			}
			last = err
			continue
		}
		return dir, nil
	}
	return "", last
}

func appSize(ctx context.Context, app string) (int64, error) {
	var size int64
	err := filepath.WalkDir(app, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil || d.IsDir() {
			return ctx.Err()
		}
		st, err := d.Info()
		if err == nil {
			size += st.Size()
		}
		return err
	})
	return size, err
}

// spctl(8) reserves exit status 3 for a denial. Other failures are not verdicts.
func assessment(status int, output string) error {
	switch status {
	case 0:
		return nil
	case 3:
		result := errBroken
		for line := range strings.SplitSeq(output, "\n") {
			switch strings.TrimSpace(line) {
			case "override=security disabled":
				return nil
			case "source=Notarized Developer ID":
				result = errPolicy
			}
		}
		return result
	default:
		return fmt.Errorf("spctl exited with status %d", status)
	}
}
