package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// personalFingerprint is cheap stat metadata for the files that decide which personal
// login is live: auth.json, the managed marker, and the legacy auth.json.bak.
// It never reads file contents, so idle polling performs no credential reads or disk writes.
type personalFingerprint struct {
	home  string
	files [3]os.FileInfo
}

func (c *Core) personalFingerprint() personalFingerprint {
	c.mu.Lock()
	homes := DiscoverCodexHomes(c.cfg.CodexHomes)
	c.mu.Unlock()
	w := NewCodexWriter(homes, c.stateDir)
	fp := personalFingerprint{home: w.PrimaryHome()}
	if fp.home == "" {
		return fp
	}
	paths := [3]string{
		filepath.Join(fp.home, "auth.json"),
		filepath.Join(fp.home, managedMarkerFile),
		filepath.Join(w.homeStashDir(fp.home), "auth.json.bak"),
	}
	for i, p := range paths {
		if info, err := os.Stat(p); err == nil {
			fp.files[i] = info
		}
	}
	return fp
}

func (fp personalFingerprint) equal(o personalFingerprint) bool {
	if fp.home != o.home {
		return false
	}
	for i := range fp.files {
		a, b := fp.files[i], o.files[i]
		if (a == nil) != (b == nil) {
			return false
		}
		if a != nil && (!os.SameFile(a, b) || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime())) {
			return false
		}
	}
	return true
}

// personalSyncKey captures what the UI renders for personal accounts (not token rotation timestamps).
func personalSyncKey(ps PersonalSync) string {
	var b strings.Builder
	b.WriteString(ps.ActiveID)
	for _, slot := range ps.Slots {
		b.WriteString("\x00")
		b.WriteString(strings.Join([]string{slot.ID, slot.Email, slot.PlanType, slot.ChatGPTAccountID, slot.ChatGPTUserID}, "\x01"))
	}
	return b.String()
}

// syncPersonal runs one automatic personal-login scan using the current daemon state.
func (c *Core) syncPersonal() (PersonalSync, error) {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.invalidLife || c.upgradeRequired || c.handoff.Load() || len(c.life.Conflicts) != 0 || c.life.Op != nil || c.life.PendingReturn != nil || c.life.TargetGrant != nil {
		return PersonalSync{}, nil
	}
	c.mu.Lock()
	d := c.daemon
	homes := DiscoverCodexHomes(c.cfg.CodexHomes)
	c.mu.Unlock()
	var st LocalState
	var hasPending bool
	if d != nil {
		st, hasPending, _, _ = d.LocalRuntimeInfo()
	}
	return c.syncPersonalWith(NewCodexWriter(homes, c.stateDir), st, hasPending)
}

// syncPersonalWith adopts any live unmanaged personal login and logs slots seen for the first time.
func (c *Core) syncPersonalWith(w *CodexWriter, st LocalState, hasPending bool) (PersonalSync, error) {
	res, err := c.personalStash.SyncAndList(w, st, hasPending)
	if err != nil {
		return res, err
	}
	if len(res.Added) > 0 {
		c.mu.Lock()
		for _, slot := range res.Added {
			c.appendLogLocked("personal", personalDetectedDetail(slot))
		}
		c.mu.Unlock()
	}
	return res, nil
}

// personalWatchLoop detects `codex login` / `codex logout` / account switches made outside the app.
// It rescans only when stat metadata changes and broadcasts only when the rendered personal list changes.
func (c *Core) personalWatchLoop(ctx context.Context, lastFP personalFingerprint, lastKey string) {
	interval := c.PersonalWatchInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		fp := c.personalFingerprint()
		if fp.equal(lastFP) {
			continue
		}
		res, err := c.syncPersonal()
		if err != nil {
			continue // Keep the old fingerprint so the next tick retries.
		}
		lastFP = fp
		key := personalSyncKey(res)
		if key == lastKey {
			continue
		}
		lastKey = key
		c.emit("snapshot", c.Snapshot())
	}
}
