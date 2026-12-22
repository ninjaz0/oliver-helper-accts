package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Kept for the full lifetime of the state lock, including removed homes
// referenced by a transaction. All acquisitions are non-blocking.
type homeLocks map[string]func()

func (l homeLocks) acquire(homes []string) error {
	paths := DiscoverCodexHomes(homes)
	if err := checkVolumes(paths); err != nil {
		return err
	}
	slices.Sort(paths)
	added := homeLocks{}
	for _, h := range paths {
		if l[h] != nil {
			continue
		}
		if err := ensurePrivateDir(h); err != nil {
			added.release()
			return err
		}
		unlock, err := acquireFileLock(filepath.Join(h, ".accts-home.lock"))
		if err != nil {
			added.release()
			if errors.Is(err, errLockBusy) {
				return fmt.Errorf("CODEX_HOME 已被占用，拒绝写入 (%s): %w", h, err)
			}
			return fmt.Errorf("CODEX_HOME 无法加锁，请检查访问权限或只读卷 (%s): %w", h, err)
		}
		added[h] = unlock
	}
	for h, u := range added {
		l[h] = u
	}
	return nil
}
func (l homeLocks) release() {
	for _, u := range l {
		u()
	}
	clear(l)
}

func (c *Core) lockNewHomes(homes []string) error {
	if len(homes) == 0 {
		return errors.New("请指定有效的 CODEX_HOME")
	}
	if err := c.locks.acquire(homes); err != nil {
		return err
	}
	c.mu.Lock()
	existing := slices.Clone(c.cfg.CodexHomes)
	c.mu.Unlock()
	for _, h := range homes {
		if slices.Contains(existing, h) {
			continue
		}
		if _, err := ReadMarker(h); !errors.Is(err, os.ErrNotExist) {
			return errors.New("新增目录中存在未处理的托管标记")
		}
		a, _, err := readHome(h)
		if err != nil || a != nil && (isSuspectedManagedAuth(a, LocalState{}, false) || c.personalStash.isManagedRefreshToken(a, LocalState{})) {
			return errors.New(changedLogin)
		}
	}
	return nil
}

var errLockBusy = errors.New("另一个 Agent 实例正在使用当前数据目录")

// Never allow MkdirAll to manufacture a missing mount point.
func checkVolumes(homes []string) error {
	for _, h := range homes {
		p := filepath.Clean(h)
		var root string
		if strings.HasPrefix(p, "/Volumes/") {
			name, _, _ := strings.Cut(strings.TrimPrefix(p, "/Volumes/"), "/")
			root = filepath.Join("/Volumes", name)
		} else if v := filepath.VolumeName(p); v != "" {
			root = v + string(filepath.Separator)
		}
		if root != "" {
			if info, err := os.Stat(root); err != nil || !info.IsDir() {
				return fmt.Errorf("CODEX_HOME 冲突，外置卷未挂载或不可访问 (%s)", root)
			}
		}
	}
	return nil
}

func preflightHomes(homes []string) error {
	if err := checkVolumes(homes); err != nil {
		return err
	}
	for _, h := range homes {
		if h == "" {
			return errors.New("CODEX_HOME 为空")
		}
		if fi, e := os.Stat(h); e == nil && !fi.IsDir() || e != nil && !errors.Is(e, os.ErrNotExist) {
			return fmt.Errorf("CODEX_HOME 不可访问 (%s)", h)
		}
		_, cfg, e := readHome(h)
		if e == nil {
			_, e = credentialStore(cfg)
		}
		if e != nil {
			return fmt.Errorf("CODEX_HOME 文件冲突 (%s): %w", h, e)
		}
		m, e := ReadMarker(h)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 {
			return fmt.Errorf("CODEX_HOME 标记冲突 (%s)", h)
		}
		if m.Phase == phaseManaged && m.Version == 1 && !m.acceptsConfig(cfg) {
			return fmt.Errorf("CODEX_HOME (%s): %s", h, changedLogin)
		}
	}
	return nil
}
