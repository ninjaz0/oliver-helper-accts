package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Kept for the full lifetime of the state lock, including removed homes
// referenced by a transaction. All acquisitions are non-blocking.
type homeLocks map[string]func()

func (l homeLocks) acquire(homes []string) error {
	paths := DiscoverCodexHomes(homes)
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
			return fmt.Errorf("CODEX_HOME 已被占用，拒绝写入 (%s): %w", h, err)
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
