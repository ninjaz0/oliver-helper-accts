package agent

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// saveWait is a tenth of the time that somebody gets to finish saving a login.
var saveWait = 100 * time.Millisecond

// releases reports that a home may be let go although its files are not what was
// left there. ChatGPT signs out by itself once a login is revoked, or rewrites
// the file, and nobody could sign out or in again after that. It takes the end
// of hosting, and nothing that is still owed: the token of a lease stays put
// until the server has revoked the computer.
func (c *Core) releases(st LocalState, ended bool) bool {
	p := c.life.PendingReturn
	if p != nil && p.ReceiptStatus == "revoked" {
		return true
	}
	return ended && st.Mode != "lease" && (p == nil || st.Mode == "share" && p.GrantID == st.GrantID)
}

// releaseHome ends hosting in a home where recoverHome cannot. An own login
// stays, a hosted or unreadable one moves aside, and then the original goes
// back if it is the recorded one. Nothing is deleted: the rest of the backup
// moves aside as a whole. It can be interrupted anywhere and done again.
// touches reports that the login changes, so ChatGPT must be closed.
func (c *Core) releaseHome(h string, d *Daemon, st LocalState, probe bool) (touches bool, err error) {
	unknown := errors.New(changedLogin)
	w := d.Writer
	authPath, markerPath, stash := filepath.Join(h, "auth.json"), filepath.Join(h, managedMarkerFile), w.homeStashDir(h)
	auth, err := readOptionalFile(authPath)
	// Somebody may be saving a login right now. What stays unreadable is broken.
	for try := 0; err == nil && !probe && auth != nil && !json.Valid(auth) && try < 10; try++ {
		time.Sleep(saveWait)
		auth, err = readOptionalFile(authPath)
	}
	if err != nil {
		return false, unknown
	}
	rawMarker, err := readOptionalFile(markerPath)
	if err != nil {
		return false, unknown
	}
	// Interpret the same bytes we recheck before removing the marker.
	m := new(ManagedMarker)
	parsed := json.Unmarshal(rawMarker, m) == nil
	p := c.life.PendingReturn
	revoked := p != nil && p.ReceiptStatus == "revoked"
	if parsed && (m.ManagedBy != "" && m.ManagedBy != managedBy || m.Version > 1 && !revoked) {
		return false, unknown // of another program, or of a newer version of this one
	}
	marked := parsed && m.ManagedBy == managedBy && m.Version == 1
	if !revoked && (m.Mode == "lease" || !hasPlaceholder(auth) && c.personalStash.isManagedRefreshToken(auth, st)) {
		return false, unknown // the server still waits for this one
	}
	saved, err := readOptionalFile(filepath.Join(stash, "auth.json.bak"))
	if err != nil {
		return false, unknown
	}
	// Losing the marker does not make an unrelated backup trustworthy.
	expected := c.life.Baselines[h].AuthSHA
	if marked {
		expected = m.OriginalAuthSHA
	}
	original := saved != nil && optionalSHA(saved) == expected && c.isLocalLogin(saved, st)
	// Without a mark only our own tokens are ours. Before hosting began a missing
	// login is a sign-out.
	keep := auth != nil && c.isLocalLogin(auth, st) || auth == nil && marked && m.Phase == phasePreparing ||
		rawMarker == nil && !hasPlaceholder(auth) && !c.personalStash.isManagedRefreshToken(auth, st)
	if probe {
		return !keep, nil
	}
	if !keep {
		// The app can reopen while waiting for an incomplete save.
		if c.DesktopRunning() {
			return true, errDesktopBusy
		}
		if auth != nil {
			if err := w.keepLogin(stash, authPath, auth); err != nil {
				return true, err
			}
		}
		var back []byte
		if original {
			back = saved
			// On restart this exact login means the restore has begun.
			// Otherwise takenBack would archive the still-needed config.
			if marked && m.Phase != phaseRestoring {
				m.Phase = phaseRestoring
				next, err := json.Marshal(m)
				if err != nil || w.changeFrom(markerPath, rawMarker, next, false) != nil {
					return true, unknown
				}
				rawMarker = next
			}
		}
		if auth != nil || back != nil {
			// Never over a login that somebody saves at this moment.
			if err := w.changeFrom(authPath, auth, back, auth == nil); err != nil {
				return true, unknown
			}
		}
	}
	if marked && (!keep || m.Phase == phaseRestoring && optionalSHA(auth) == m.OriginalAuthSHA) {
		if err := w.releaseConfig(h, stash, m); err != nil {
			return true, unknown
		}
	}
	if rawMarker != nil && !marked {
		if err := w.setAside(stash, "marker", rawMarker); err != nil {
			return !keep, err
		}
	}
	if err := archiveStash(stash); err != nil {
		return !keep, err
	}
	if rawMarker != nil {
		if err := w.changeFrom(markerPath, rawMarker, nil, false); err != nil {
			return !keep, unknown
		}
	}
	auth, cfg, err := readHome(h)
	if err != nil {
		return !keep, unknown
	}
	c.life.Baselines[h] = baseline(auth, cfg)
	return !keep, nil
}

// releaseConfig takes back what hosting changed in config.toml. Where the person
// has changed that themselves, it is theirs.
func (w *CodexWriter) releaseConfig(h, stash string, m *ManagedMarker) error {
	path := filepath.Join(h, "config.toml")
	cfg, err := readOptionalFile(path)
	if err != nil {
		return err
	}
	saved, err := readOptionalFile(filepath.Join(stash, "config.toml.bak"))
	if err != nil || cfg == nil || m.Version == 1 && optionalSHA(saved) != m.OriginalConfigSHA || saved == nil && !m.ConfigCreatedByAgent {
		return err
	}
	after := saved
	if optionalSHA(cfg) != m.ConfigManagedSHA256 {
		if !m.acceptsConfig(cfg) {
			return nil
		}
		if after, err = restoreStoreSetting(cfg, saved); err != nil {
			return nil
		}
	}
	if optionalSHA(after) == optionalSHA(cfg) {
		return nil
	}
	return w.changeFrom(path, cfg, after, false)
}

// A slow writer can finish through its open handle even after auth.json
// has been replaced. Keep the file itself, not just its incomplete contents.
func (w *CodexWriter) keepLogin(stash, path string, raw []byte) error {
	if json.Valid(raw) {
		return w.setAside(stash, "auth.json", raw)
	}
	if err := ensurePrivateDir(stash); err != nil {
		return err
	}
	name := "auth.json.kept-" + fileSHA256(raw)[:12]
	dest := filepath.Join(stash, name)
	if old, err := os.Lstat(dest); err == nil {
		if live, err := os.Lstat(path); err == nil && os.SameFile(old, live) {
			return syncDir(stash)
		}
		dest += "-" + rand.Text()
	}
	if w.beforeWrite != nil {
		if err := w.beforeWrite(dest); err != nil {
			return err
		}
	}
	if err := os.Link(path, dest); err != nil {
		// A home on another volume cannot link into the state directory.
		if fileInUse(err) {
			return err
		}
		aside, err := os.MkdirTemp(filepath.Dir(path), ".accts-kept-*")
		if err != nil {
			return err
		}
		if err := hardenPrivatePath(aside, true); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
		dest = filepath.Join(aside, name)
		if err := os.Link(path, dest); err != nil {
			_ = os.Remove(aside)
			if fileInUse(err) {
				return err
			}
			// A volume without hard links must not block signing in again.
			return w.setAside(stash, "auth.json", raw)
		}
		stash = aside
	}
	if err := checkUnchanged(dest, raw); err != nil {
		return err
	}
	return syncDir(stash)
}

// setAside keeps what a home had next to its backup.
func (w *CodexWriter) setAside(stash, name string, raw []byte) error {
	if err := ensurePrivateDir(stash); err != nil {
		return err
	}
	path := filepath.Join(stash, name+".kept-"+fileSHA256(raw)[:12])
	if w.beforeWrite != nil {
		if err := w.beforeWrite(path); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(path); err == nil {
		if checkUnchanged(path, raw) == nil {
			return syncDir(stash)
		}
		path += "-" + rand.Text()
	}
	return atomicCreateFile(path, raw)
}

// hasPlaceholder recognizes the login of a shared account, also after ChatGPT
// has written it again. Only we put this token there, and it is worth nothing.
func hasPlaceholder(auth []byte) bool {
	var doc CodexAuthFile
	return json.Unmarshal(auth, &doc) == nil && doc.Tokens.RefreshToken == vault.PlaceholderRefreshToken
}
