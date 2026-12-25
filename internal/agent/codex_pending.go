package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// A V1 push has no lifecycle operation. Keep before-images only in a
// short-lived private .pending file, never in the grant metadata.
type undoFile struct {
	Path   string
	Home   string `json:",omitempty"`
	Before []byte
	After  []string
}

type pendingWrite struct {
	path      string
	withState bool
	files     []undoFile
}

func (w *CodexWriter) pendingWritePath() string {
	return filepath.Join(filepath.Dir(w.StashDir), "agent-state.json.pending")
}

func (w *CodexWriter) change(path string, data []byte, create bool) error {
	before, err := readOptionalFile(path)
	if err != nil {
		return err
	}
	return w.changeFrom(path, before, data, create)
}

// changeFrom replaces the exact content that the caller examined. A person may
// sign in between that check and this write, and their login must win.
func (w *CodexWriter) changeFrom(path string, before, data []byte, create bool) error {
	return w.changeChecked(path, before, data, create, nil)
}

func (w *CodexWriter) changeChecked(path string, before, data []byte, create bool, check func() error) error {
	if w.beforeWrite != nil {
		if err := w.beforeWrite(path); err != nil {
			return err
		}
	}
	if err := checkUnchanged(path, before); err != nil {
		return err
	}
	if p := w.pending; p != nil {
		i := slices.IndexFunc(p.files, func(f undoFile) bool { return f.Path == path })
		if i < 0 {
			i = len(p.files)
			p.files = append(p.files, undoFile{Path: path, Home: w.homeOf(path), Before: before})
		} else if !slices.Contains(p.files[i].After, optionalSHA(before)) {
			return errors.New(changedLogin)
		}
		p.files[i].After = append(p.files[i].After, optionalSHA(data))
		raw, err := json.Marshal(p.files)
		if err != nil {
			return err
		}
		if w.beforeWrite != nil {
			if err = w.beforeWrite(p.path); err != nil {
				return err
			}
		}
		if err = atomicWriteFile(p.path, raw, 0600); err != nil {
			return err
		}
		if err = checkUnchanged(path, before); err != nil {
			return err
		}
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if data == nil {
		return removeUnchanged(path, func() error { return checkUnchanged(path, before) })
	}
	if create {
		return atomicCreateFile(path, data)
	}
	return w.replaceUnchanged(path, before, data)
}

// replaceUnchanged compares once more when the new file is complete. Writing
// and syncing it takes long enough for a sign-in to finish in between.
func (w *CodexWriter) replaceUnchanged(path string, before, data []byte) error {
	return publishFile(path, data, 0600, func(src, dst string) error {
		if w.beforeReplace != nil {
			w.beforeReplace(dst)
		}
		check := func() error { return checkUnchanged(dst, before) }
		// First of all: on Windows the replacement also changes permissions, and
		// a link placed here meanwhile would pass them on to its target.
		if err := check(); err != nil {
			return err
		}
		if before != nil && filepath.Base(dst) == "config.toml" {
			// This one is not secret, and who may read it is not up to us.
			if err := copyAccess(dst, src); err != nil {
				return err
			}
		}
		return replaceFile(src, dst, check)
	})
}

// homeOf returns the login directory that a file or its backup belongs to.
func (w *CodexWriter) homeOf(path string) string {
	dir := filepath.Dir(path)
	for _, home := range w.Homes {
		if dir == filepath.Clean(home) || dir == w.homeStashDir(home) {
			return home
		}
	}
	return ""
}

func (w *CodexWriter) undoPush() error {
	path := w.pendingWritePath()
	raw, err := readOptionalFile(path)
	if err != nil || raw == nil {
		return err
	}
	var files []undoFile
	if json.Unmarshal(raw, &files) != nil || len(files) == 0 {
		return errors.New(badState)
	}
	allowed := map[string]bool{filepath.Join(filepath.Dir(w.StashDir), "agent-state.json"): true}
	for _, home := range w.Homes {
		for _, name := range []string{managedMarkerFile, "auth.json", "config.toml"} {
			allowed[filepath.Join(home, name)] = true
		}
		for _, name := range []string{"auth.json.bak", "config.toml.bak", "config.toml.absent"} {
			allowed[filepath.Join(w.homeStashDir(home), name)] = true
		}
	}
	if err = checkVolumes(w.Homes); err != nil {
		return err
	}
	for _, f := range files {
		home := f.Home
		if home == "" && slices.Contains([]string{managedMarkerFile, "auth.json", "config.toml"}, filepath.Base(f.Path)) && filepath.Dir(filepath.Dir(f.Path)) != w.StashDir {
			home = filepath.Dir(f.Path) // a journal without directories
		}
		if !allowed[f.Path] && len(f.After) > 0 && home != "" && !slices.Contains(w.Homes, home) {
			return fmt.Errorf("上次写入未完成，且涉及目录 %s，请加回这个目录后重试", home)
		}
	}
	for _, f := range files {
		if !allowed[f.Path] || len(f.After) == 0 {
			return errors.New(badState)
		}
		delete(allowed, f.Path)
	}
	// Never overwrite a login changed outside this transaction. Leave the
	// journal intact if a rollback itself is interrupted.
	for _, f := range slices.Backward(files) {
		current, e := readOptionalFile(f.Path)
		if e != nil {
			return e
		}
		if optionalSHA(current) == optionalSHA(f.Before) {
			continue
		}
		if !slices.Contains(f.After, optionalSHA(current)) {
			// A person who signed in or edited the configuration after the
			// interruption keeps that file. Refusing here would leave no
			// command that can finish the recovery.
			if name := filepath.Base(f.Path); name != "auth.json" && name != "config.toml" {
				return errors.New(changedLogin)
			}
			if e = w.keepReplacedLogin(f, files); e != nil {
				return e
			}
			continue
		}
		if f.Before == nil {
			e = removeUnchanged(f.Path, func() error { return checkUnchanged(f.Path, current) })
		} else {
			e = w.replaceUnchanged(f.Path, current, f.Before)
		}
		if e != nil {
			return e
		}
	}
	return removeFile(path)
}

// keepReplacedLogin saves the personal login that the interrupted write had
// replaced, unless it is already in the personal store or was a managed one.
func (w *CodexWriter) keepReplacedLogin(f undoFile, files []undoFile) error {
	home := filepath.Dir(f.Path)
	managed := slices.ContainsFunc(files, func(m undoFile) bool {
		return m.Path == filepath.Join(home, managedMarkerFile) && m.Before != nil
	})
	if filepath.Base(f.Path) != "auth.json" || f.Before == nil || managed || w.hasPersonalCopy(f.Before) {
		return nil
	}
	if err := ensurePrivateDir(w.homeStashDir(home)); err != nil {
		return err
	}
	path := filepath.Join(w.homeStashDir(home), "auth.json.kept-"+optionalSHA(f.Before)[:12])
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	return atomicCreateFile(path, f.Before)
}

func (d *Daemon) recoverPush() error {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	if _, err := os.Lstat(d.Writer.pendingWritePath()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := d.Writer.undoPush(); err != nil {
		return err
	}
	d.state = LocalState{}
	d.offlinePark, d.pendingUpload = nil, nil
	return d.loadLocalState()
}

func (w CodexWriter) applyPush(st LocalState, tokens CodexAuthTokens, saveState bool) error {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	if w.expected != nil {
		return w.applyManagedAuth(st.GrantID, st.AccountID, st.Mode, st.Generation, tokens)
	}
	path := w.pendingWritePath()
	if err := w.checkPendingPush(); err != nil {
		return err
	}
	w.pending = &pendingWrite{path: path, withState: saveState}
	err := w.applyManagedAuth(st.GrantID, st.AccountID, st.Mode, st.Generation, tokens)
	if err == nil && saveState {
		var data []byte
		data, err = json.MarshalIndent(st, "", "  ")
		if err == nil {
			err = w.change(filepath.Join(filepath.Dir(w.StashDir), "agent-state.json"), data, false)
		}
	}
	if err == nil && w.beforeWrite != nil {
		err = w.beforeWrite(path)
	}
	if err == nil {
		err = removeFile(path)
		if err == nil {
			return nil
		}
		if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
			return nil
		}
	}
	return errors.Join(err, w.undoPush())
}

// holds reports that every login folder already has exactly these tokens for
// this grant.
func (w *CodexWriter) holds(st LocalState, tokens CodexAuthTokens) bool {
	if w.checkPendingPush() != nil {
		return false
	}
	for _, h := range w.TargetHomes(st.Mode) {
		auth, cfg, err := readHome(h)
		m, e := ReadMarker(h)
		var doc CodexAuthFile
		if err != nil || e != nil || m.Phase != phaseManaged || m.Generation != st.Generation || !isProvenOwnedByGrant(m, auth, st) || !m.acceptsConfig(cfg) ||
			json.Unmarshal(auth, &doc) != nil || doc.Tokens != tokens {
			return false
		}
	}
	return true
}

func (w *CodexWriter) checkPendingPush() error {
	if _, err := os.Lstat(w.pendingWritePath()); !errors.Is(err, os.ErrNotExist) {
		return errors.New("上次写入未完成，请重启恢复")
	}
	return nil
}
