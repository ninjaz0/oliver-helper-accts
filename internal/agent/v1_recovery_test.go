package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

func recoveryDaemon(t *testing.T) *Daemon {
	t.Helper()
	// The CLI resolves directories, and a temporary directory can be a link.
	dir := func() string {
		path, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	d := NewDaemon("", nil, dir(), []string{dir(), dir()})
	d.Desktop = nil
	for _, h := range d.Writer.Homes {
		writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
		writeTestFile(t, filepath.Join(h, "config.toml"), "model = 'local'\n")
	}
	return d
}

func recoveryPush(mode string) hub.ServerMessage {
	return hub.ServerMessage{GrantID: mode, AccountID: "a", Mode: mode, Generation: 1, AccessToken: mode, RefreshToken: "fixture"}
}
func recoverySnapshot(t *testing.T, d *Daemon) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range append(d.Writer.Homes, d.StateDir) {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				out[path] = readTestFile(t, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}
func TestPushRollbackEveryWrite(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		t.Run(mode, func(t *testing.T) {
			d := recoveryDaemon(t)
			if mode == "lease" {
				if _, err := d.applyPush(recoveryPush("share")); err != nil {
					t.Fatal(err)
				}
			}
			old := d.state
			before := recoverySnapshot(t, d)
			for fail := 1; ; fail++ {
				step := 0
				d.Writer.beforeWrite = func(path string) error {
					step++
					if step == fail {
						return os.ErrPermission
					}
					return nil
				}
				_, err := d.applyPush(recoveryPush(mode))
				if err == nil {
					if fail <= 5 || step >= fail {
						t.Fatal("fault not reached", fail, step)
					}
					break
				}
				if !errors.Is(err, os.ErrPermission) || step != fail || d.state != old {
					t.Fatalf("write %d: %v", fail, err)
				}
				after := recoverySnapshot(t, d)
				if len(before) != len(after) {
					t.Fatal("file count changed", fail)
				}
				for path, data := range before {
					if after[path] != data {
						t.Fatal("file changed", fail, path)
					}
				}
			}
		})
	}
}

func TestPushRestartBeforeStateWrite(t *testing.T) {
	d := recoveryDaemon(t)
	d.Writer.beforeWrite = func(path string) error {
		if path == d.stateFilePath() {
			panic("interrupt")
		}
		return nil
	}
	func() {
		defer func() {
			if recover() != "interrupt" {
				t.Fatal("no interruption")
			}
		}()
		_, _ = d.applyPush(recoveryPush("share"))
	}()
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	if err := fresh.recoverPush(); err != nil {
		t.Fatal(err)
	}
	for _, h := range fresh.Writer.Homes {
		wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
		wantAbsent(t, filepath.Join(h, managedMarkerFile))
	}
	wantAbsent(t, fresh.Writer.pendingWritePath())
}

// wipe takes a hosted login back, like the cleanup of an interrupted one.
func (d *Daemon) wipe(msg hub.ServerMessage) (ack struct {
	Wiped, RestoredBackup bool
	Error                 string
}) {
	restored, err := d.guardedCleanup(msg.GrantID)
	if err == nil && d.state.GrantID != "" {
		err = d.clearState()
	}
	if ack.Wiped, ack.RestoredBackup = err == nil, restored; err != nil {
		ack.Error = err.Error()
	}
	return ack
}

func TestWipeRecoveryEveryWrite(t *testing.T) {
	msg := recoveryPush("share")
	for fail := 1; ; fail++ {
		d := recoveryDaemon(t)
		if _, err := d.applyPush(msg); err != nil {
			t.Fatal(err)
		}
		step := 0
		d.Writer.beforeWrite = func(path string) error {
			step++
			if step == fail {
				return os.ErrPermission
			}
			return nil
		}
		ack := d.wipe(msg)
		if ack.Wiped {
			if fail < 10 || step >= fail {
				t.Fatal("missed write", fail)
			}
			break
		}
		fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
		fresh.Desktop = nil
		if fresh.loadErr != nil {
			t.Fatal(fresh.loadErr)
		}
		retry := fresh.wipe(msg)
		// The last write only forgets the grant. The files are back before it.
		if !retry.Wiped {
			t.Fatal(fail, retry.Error)
		}
		for _, h := range d.Writer.Homes {
			wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
		}
		if restored := NewDaemon("", nil, d.StateDir, d.Writer.Homes); restored.loadErr != nil || restored.state.GrantID != "" {
			t.Fatal("the grant is still recorded", fail)
		}
	}
}
func TestMissingOneMarkerBlocksCleanupAndLease(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(d.Writer.Homes[1], managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	if d.wipe(msg).Wiped || d.state.GrantID != "share" {
		t.Fatal("confirmed missing marker")
	}
	if _, err := d.applyPush(recoveryPush("lease")); err == nil {
		t.Fatal("ignored missing marker")
	}
}
func TestLeaseIgnoresUnmanagedConfig(t *testing.T) {
	d := recoveryDaemon(t)
	path := filepath.Join(d.Writer.Homes[1], "config.toml")
	writeTestFile(t, path, "bad = [")
	if _, err := d.applyPush(recoveryPush("lease")); err != nil {
		t.Fatal(err)
	}
	wantFile(t, path, "bad = [")
}
func TestProcessAndProxyDiagnostics(t *testing.T) {
	for _, exe := range []string{"codex-notes", "notchatgpt", "/codex/other", "ChatGPT Helper Tools"} {
		if usageExecutable(exe) {
			t.Fatal(exe)
		}
	}
	for _, exe := range []string{"codex", "/Applications/Codex.app/Contents/MacOS/Codex", "Codex Helper (Renderer)", `C:\Program Files\ChatGPT.exe`} {
		if !usageExecutable(exe) {
			t.Fatal(exe)
		}
	}
}
func TestLeasePreflightIgnoresUnmanagedSecondary(t *testing.T) {
	s, m := usageStream(t, "lease", true)
	if _, err := s.apply(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, filepath.Join(s.d.Writer.Homes[1], managedMarkerFile))
}

func TestCleanupChecksOriginalTargetsAndBinding(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	homes := d.Writer.Homes
	d.Writer.Homes = homes[:1]
	if d.wipe(msg).Wiped {
		t.Fatal("lost secondary")
	}
	d.Writer.Homes = homes
	if !d.wipe(msg).Wiped {
		t.Fatal("not cleaned up")
	}
}

func TestPushKeepsDifferentLegacyBackupAndLiveLogin(t *testing.T) {
	d := recoveryDaemon(t)
	home := d.Writer.Homes[1]
	stash := d.Writer.homeStashDir(home)
	if err := os.MkdirAll(stash, 0700); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(stash, "auth.json.bak")
	writeTestFile(t, bak, "previous")
	if _, err := d.applyPush(recoveryPush("share")); err == nil {
		t.Fatal("overwrote unsaved personal login")
	}
	wantFile(t, bak, "previous")
	for _, h := range d.Writer.Homes {
		wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
	}
}
func TestRestartAfterLastCleanupRenameFails(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	d.Writer.beforeWrite = func(path string) error {
		if path == d.stateFilePath() && d.state.GrantID == "" {
			return os.ErrPermission
		}
		return nil
	}
	if d.wipe(msg).Wiped {
		t.Fatal("done before it was saved")
	}
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	if err := fresh.resumeCleanup(); err != nil {
		t.Fatal(err)
	}
	if fresh.state.GrantID != "" {
		t.Fatal("the grant is still recorded")
	}
}

// interruptPush stops the process after both homes were written but before
// the state file was.
func interruptPush(t *testing.T, d *Daemon) *Daemon {
	t.Helper()
	d.Writer.beforeWrite = func(path string) error {
		if path == d.stateFilePath() {
			panic("interrupt")
		}
		return nil
	}
	func() {
		defer func() {
			if recover() != "interrupt" {
				t.Fatal("no interruption")
			}
		}()
		_, _ = d.applyPush(recoveryPush("share"))
	}()
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	return fresh
}

func TestRecoveryKeepsLoginMadeAfterInterruption(t *testing.T) {
	d := recoveryDaemon(t)
	fresh := interruptPush(t, d)
	own := strings.Replace(personalLogin, "{", `{"signed_in_again":true,`, 1)
	writeTestFile(t, filepath.Join(d.Writer.Homes[0], "auth.json"), own)
	if err := os.Remove(NewPersonalStash(d.StateDir).path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := fresh.recoverPush(); err != nil {
		t.Fatal("no way out of the interrupted write", err)
	}
	wantFile(t, filepath.Join(d.Writer.Homes[0], "auth.json"), own)
	wantFile(t, filepath.Join(d.Writer.Homes[1], "auth.json"), personalLogin)
	for _, h := range d.Writer.Homes {
		wantAbsent(t, filepath.Join(h, managedMarkerFile))
	}
	wantAbsent(t, fresh.Writer.pendingWritePath())
	kept, _ := filepath.Glob(filepath.Join(fresh.Writer.homeStashDir(d.Writer.Homes[0]), "auth.json.kept-*"))
	if len(kept) != 1 || readTestFile(t, kept[0]) != personalLogin {
		t.Fatal("lost the login that the interrupted write replaced", kept)
	}
	// The agent works normally again.
	if _, err := fresh.applyPush(recoveryPush("share")); err != nil {
		t.Fatal(err)
	}
}

// Signing in personally while hosting is on is ordinary. The login must stay,
// and withdrawing the grant must still complete.
func TestWipeKeepsPersonalLoginMadeWhileManaged(t *testing.T) {
	const own = `{"OPENAI_API_KEY":"mine"}`
	for _, mode := range []string{"share", "lease"} {
		for _, crash := range []bool{false, true} {
			d := recoveryDaemon(t)
			msg := recoveryPush(mode)
			if _, err := d.applyPush(msg); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(d.Writer.Homes[0], "auth.json")
			if crash {
				// The plan is saved, restoring fails, then the person signs in.
				d.Writer.beforeWrite = func(p string) error {
					if p == path {
						return os.ErrPermission
					}
					return nil
				}
				if d.wipe(msg).Wiped || d.state.Cleanup == nil {
					t.Fatal("cleanup was not interrupted")
				}
			}
			writeTestFile(t, path, own)
			fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
			fresh.Desktop = nil
			if err := errors.Join(fresh.recoverPush(), fresh.resumeCleanup()); err != nil {
				t.Fatal(mode, crash, err)
			}
			if ack := fresh.wipe(msg); !ack.Wiped {
				t.Fatal(mode, crash, ack.Error)
			}
			wantFile(t, path, own)
			wantAbsent(t, filepath.Join(d.Writer.Homes[0], managedMarkerFile))
			if mode == "share" {
				wantFile(t, filepath.Join(d.Writer.Homes[1], "auth.json"), personalLogin)
			}
			if err := errors.Join(NewDaemon("", nil, d.StateDir, d.Writer.Homes).loadErr, fresh.resumeCleanup()); err != nil || fresh.state.Cleanup != nil {
				t.Fatal("left something that blocks the next start", err)
			}
		}
	}
}

// A share rewritten by Codex keeps the placeholder token and is still managed.
func TestWipeRemovesRewrittenShare(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.Writer.Homes[0], "auth.json")
	writeTestFile(t, path, strings.Replace(readTestFile(t, path), "{", `{"rewritten":true,`, 1))
	if ack := d.wipe(msg); !ack.Wiped {
		t.Fatal(ack.Error)
	}
	wantFile(t, path, personalLogin)
}

func TestLoginDuringTakeoverIsNeverOverwritten(t *testing.T) {
	d := recoveryDaemon(t)
	path := filepath.Join(d.Writer.Homes[0], "auth.json")
	const late = `{"OPENAI_API_KEY":"signed in just now"}`
	d.Writer.beforeWrite = func(p string) error {
		if p == path {
			d.Writer.beforeWrite = nil
			writeTestFile(t, path, late)
		}
		return nil
	}
	if _, err := d.applyPush(recoveryPush("share")); err == nil {
		t.Fatal("took over a login that nobody checked")
	}
	wantFile(t, path, late)
	wantFile(t, filepath.Join(d.Writer.Homes[1], "auth.json"), personalLogin)
	wantAbsent(t, d.Writer.pendingWritePath())
}

func TestRecoveryNeedsEveryOriginalDirectory(t *testing.T) {
	// An interrupted write names the directory it needs.
	i := recoveryDaemon(t)
	interruptPush(t, i)
	short := NewDaemon("", nil, i.StateDir, i.Writer.Homes[:1])
	if err := short.recoverPush(); err == nil || !strings.Contains(err.Error(), i.Writer.Homes[1]) {
		t.Fatal(err)
	}
	if err := NewDaemon("", nil, i.StateDir, i.Writer.Homes).recoverPush(); err != nil {
		t.Fatal(err)
	}
}

// The new file is complete and synced, and only the rename is left.
func TestLoginJustBeforeReplaceWins(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		d := recoveryDaemon(t)
		msg := recoveryPush(mode)
		if _, err := d.applyPush(msg); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(d.Writer.Homes[0], "auth.json")
		const late = `{"OPENAI_API_KEY":"signed in just now"}`
		d.Writer.beforeReplace = func(p string) {
			if p == path {
				writeTestFile(t, path, late)
			}
		}
		if ack := d.wipe(msg); ack.Wiped {
			t.Fatal(mode, "confirmed although the login changed")
		}
		wantFile(t, path, late)
		d.Writer.beforeReplace = nil
		if ack := d.wipe(msg); !ack.Wiped {
			t.Fatal(mode, ack.Error)
		}
		wantFile(t, path, late)
	}
}

// After the plan is saved the person signs out, or puts the original back.
func TestCleanupPlanFollowsLaterSignOut(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		for _, put := range []string{"", personalLogin} {
			d := recoveryDaemon(t)
			msg := recoveryPush(mode)
			if _, err := d.applyPush(msg); err != nil {
				t.Fatal(err)
			}
			home := d.Writer.Homes[0]
			path := filepath.Join(home, "auth.json")
			writeTestFile(t, path, `{"OPENAI_API_KEY":"mine"}`)
			d.Writer.beforeWrite = func(p string) error {
				if p == filepath.Join(home, managedMarkerFile) {
					return os.ErrPermission
				}
				return nil
			}
			if d.wipe(msg).Wiped || d.state.Cleanup == nil {
				t.Fatal("cleanup was not interrupted")
			}
			if put == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, path, put)
			}
			fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
			fresh.Desktop = nil
			if err := fresh.resumeCleanup(); err != nil {
				t.Fatal(mode, put == "", err)
			}
			wantFile(t, path, personalLogin)
			wantAbsent(t, filepath.Join(home, managedMarkerFile))
		}
	}
}

func TestEarlyInterruptionNamesTheDirectory(t *testing.T) {
	d := recoveryDaemon(t)
	second := d.Writer.Homes[1]
	d.Writer.beforeWrite = func(p string) error {
		if p == filepath.Join(second, managedMarkerFile) {
			panic("interrupt")
		}
		return nil
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = d.applyPush(recoveryPush("share"))
	}()
	if err := NewDaemon("", nil, d.StateDir, d.Writer.Homes[:1]).recoverPush(); err == nil || !strings.Contains(err.Error(), second) {
		t.Fatal(err)
	}
	if err := NewDaemon("", nil, d.StateDir, d.Writer.Homes).recoverPush(); err != nil {
		t.Fatal(err)
	}
}

func TestRestoredConfigDoesNotBlockRetry(t *testing.T) {
	d := recoveryDaemon(t)
	if _, err := d.applyPush(recoveryPush("share")); err != nil {
		t.Fatal(err)
	}
	home := d.Writer.Homes[0]
	config := filepath.Join(home, "config.toml")
	writeTestFile(t, config, readTestFile(t, config)+"approval = 'mine'\n")
	d.Writer.beforeWrite = func(p string) error {
		if p == filepath.Join(d.Writer.homeStashDir(home), "config.toml.bak") {
			return os.ErrPermission
		}
		return nil
	}
	if d.wipe(recoveryPush("share")).Wiped {
		t.Fatal("cleanup was not interrupted")
	}
	d.Writer.beforeWrite = nil
	if ack := d.wipe(recoveryPush("share")); !ack.Wiped {
		t.Fatal(ack.Error)
	}
	if got := readTestFile(t, config); !strings.Contains(got, "approval") || strings.Contains(got, "cli_auth_credentials_store") {
		t.Fatal(got)
	}
}

func TestOldJournalNamesTheDirectory(t *testing.T) {
	d := recoveryDaemon(t)
	interruptPush(t, d)
	path := d.Writer.pendingWritePath()
	var files []map[string]any
	if err := json.Unmarshal([]byte(readTestFile(t, path)), &files); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		delete(f, "Home")
	}
	saveFixture(t, path, files)
	if err := NewDaemon("", nil, d.StateDir, d.Writer.Homes[:1]).recoverPush(); err == nil || !strings.Contains(err.Error(), d.Writer.Homes[1]) {
		t.Fatal(err)
	}
	if err := NewDaemon("", nil, d.StateDir, d.Writer.Homes).recoverPush(); err != nil {
		t.Fatal(err)
	}
}

func TestMissingLoginCannotStartCleanupPlan(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	h := d.Writer.Homes[0]
	auth := filepath.Join(h, "auth.json")
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if d.wipe(msg).Wiped || d.state.Cleanup != nil {
			t.Fatal("treated a missing login as an interrupted restore")
		}
		wantAbsent(t, auth)
		wantFile(t, filepath.Join(d.Writer.homeStashDir(h), "auth.json.bak"), personalLogin)
	}
}
