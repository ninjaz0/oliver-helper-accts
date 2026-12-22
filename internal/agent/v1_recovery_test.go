package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		if !retry.Wiped || !retry.RestoredBackup || retry != fresh.wipe(msg) {
			t.Fatal(fail, retry.Error)
		}
		for _, h := range d.Writer.Homes {
			wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
		}
		restored := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
		if retry != restored.wipe(msg) {
			t.Fatal("lost receipt", fail)
		}
		confirm := msg
		confirm.Type = "wipe_confirmed"
		confirm.OK = true
		restored.confirmCleanup(confirm)
		if restored.state.PendingWipeAck != nil || retry != restored.wipe(msg) {
			t.Fatal("wrong confirmed receipt", fail)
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
	if !(proxySettings{PAC: true}).pacOnly() || (proxySettings{PAC: true, HTTP: "manual"}).pacOnly() {
		t.Fatal("PAC diagnostic")
	}
	if strings.Contains(certExpiredError().Error(), "renew") || errAccessDenied.Error() == certExpiredError().Error() {
		t.Fatal("wrong recovery advice")
	}
}
func TestHandoffWriteReadiness(t *testing.T) {
	dir, h := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "update-handoff.json")
	writeTestFile(t, path, "{")
	if r, e := CheckCompat(dir, []string{h}, 2, SnapshotSchemaVersion); e == nil || r.Compatible || r.WriteReady == nil || *r.WriteReady || r.WriteBlock == "" {
		t.Fatal(r, e)
	}
	app := filepath.Join(dir, "test.app")
	rec := UpdateRecord{HostPID: 1, HelperPID: 2, App: app, Stage: stagePath(app, 2), Phase: "ready"}
	if e := rec.Save(dir); e != nil {
		t.Fatal(e)
	}
	if r, e := CheckCompat(dir, []string{h}, 2, SnapshotSchemaVersion); e != nil || !r.Compatible || *r.WriteReady {
		t.Fatal(r, e)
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
	d.connectedDevice = "original"
	if !d.wipe(msg).Wiped {
		t.Fatal("missing receipt")
	}
	fresh := NewDaemon("", nil, d.StateDir, homes)
	var sent []hub.AgentMessage
	fresh.enqueue = func(m hub.AgentMessage) { sent = append(sent, m) }
	for _, id := range []string{"other", "original"} {
		if err := fresh.handleMessage(hub.ServerMessage{Type: "welcome", DeviceID: id}); err != nil {
			t.Fatal(err)
		}
		if id == "other" && len(sent) != 0 {
			t.Fatal("replayed to wrong device")
		}
	}
	if len(sent) != 1 || !sent[0].RestoredBackup {
		t.Fatal("missing bound receipt")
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
		if path == d.stateFilePath() && d.state.PendingWipeAck != nil {
			return os.ErrPermission
		}
		return nil
	}
	if d.wipe(msg).Wiped {
		t.Fatal("confirmed before durable receipt")
	}
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	if err := fresh.resumeCleanup(); err != nil {
		t.Fatal(err)
	}
	if p := fresh.state.PendingWipeAck; p == nil || !p.RestoredBackup || fresh.state.GrantID != "" {
		t.Fatal("lost result")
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

func TestWipeWithoutStateReportsLeftoverLogin(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{d.stateFilePath(), filepath.Join(d.Writer.Homes[0], managedMarkerFile)} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	if ack := fresh.wipe(msg); ack.Wiped || ack.Error == "" {
		t.Fatal("reported a login that is still in place as cleaned", ack)
	}
	writeTestFile(t, filepath.Join(d.Writer.Homes[0], "auth.json"), personalLogin)
	if ack := fresh.wipe(msg); !ack.Wiped {
		t.Fatal(ack)
	}
}

func TestReceiptsStayBounded(t *testing.T) {
	d := recoveryDaemon(t)
	for i := range 3 * maxReceipts {
		msg := recoveryPush("share")
		msg.Generation = int64(i + 1)
		if _, err := d.applyPush(msg); err != nil {
			t.Fatal(err)
		}
		if ack := d.wipe(msg); !ack.Wiped {
			t.Fatal(ack.Error)
		}
		if i%2 == 0 {
			d.confirmCleanup(hub.ServerMessage{Type: "wipe_confirmed", OK: true, GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation})
		}
	}
	pending := 0
	for p := d.state.PendingWipeAck; p != nil; p = p.Previous {
		pending++
	}
	if pending != maxReceipts || len(*d.state.WipeHistory) != maxReceipts {
		t.Fatal(pending, len(*d.state.WipeHistory))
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

// A lease login with an unknown token may be a rotation. Nothing is confirmed,
// nothing is stored that blocks a start, and an explicit restore keeps it.
func TestUnclearLeaseLoginHasAWayOut(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("lease")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.Writer.Homes[0], "auth.json")
	const unknown = `{"tokens":{"access_token":"x","refresh_token":"someone"}}`
	writeTestFile(t, path, unknown)
	if ack := d.wipe(msg); ack.Wiped || d.state.Cleanup != nil {
		t.Fatal(ack, d.state.Cleanup)
	}
	d.keepLogin = true
	d.state.Cleanup = &cleanupPlan{Homes: map[string]string{d.Writer.Homes[0]: optionalSHA([]byte(personalLogin))}, Receipt: &PendingWipeAck{Type: "wipe_ack", GrantID: "lease", AccountID: "a", Generation: 1}}
	if err := d.resumeCleanup(); err != nil {
		t.Fatal(err)
	}
	wantFile(t, path, unknown)
	if d.state.PendingWipeAck != nil || d.state.GrantID != "" {
		t.Fatal("confirmed an unclear login", d.state)
	}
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

func TestCleanupNeedsEveryOriginalDirectory(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	d.state.ManagedHomesSHA = "" // as written by 0.5.1
	if err := d.saveLocalStateLocked(); err != nil {
		t.Fatal(err)
	}
	homes := d.Writer.Homes
	open := func(homes []string) *Daemon {
		f := NewDaemon("", nil, d.StateDir, homes)
		f.Desktop = nil
		return f
	}
	if ack := open(homes[:1]).wipe(msg); ack.Wiped || !strings.Contains(ack.Error, "codex-home") {
		t.Fatal(ack)
	}
	if ack := open(homes).wipe(msg); !ack.Wiped {
		t.Fatal(ack.Error)
	}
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

func TestLeaseWithoutStateIsNotReportedClean(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("lease")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{d.stateFilePath(), filepath.Join(d.Writer.Homes[0], managedMarkerFile)} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	if ack := fresh.wipe(msg); ack.Wiped {
		t.Fatal("a lease login is still in place")
	}
	// Signing out is a way out.
	if err := os.Remove(filepath.Join(d.Writer.Homes[0], "auth.json")); err != nil {
		t.Fatal(err)
	}
	if ack := fresh.wipe(msg); !ack.Wiped {
		t.Fatal(ack.Error)
	}
}

func TestWriteReadinessCoversRecovery(t *testing.T) {
	d := recoveryDaemon(t)
	writeTestFile(t, d.Writer.pendingWritePath(), "{")
	if h, err := CheckCompat(d.StateDir, d.Writer.Homes, 2, SnapshotSchemaVersion); err != nil || *h.WriteReady || h.WriteBlock == "" {
		t.Fatal(h, err)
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

func TestManualRecoveryRetiresOldBackups(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("share")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.stateFilePath()); err != nil {
		t.Fatal(err)
	}
	for _, h := range d.Writer.Homes {
		_ = os.Remove(filepath.Join(h, managedMarkerFile))
		writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
	}
	fresh := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	fresh.Desktop = nil
	if ack := fresh.wipe(msg); !ack.Wiped {
		t.Fatal(ack.Error)
	}
	one := NewDaemon("", nil, d.StateDir, d.Writer.Homes[:1])
	one.Desktop = nil
	if ack := one.wipe(msg); !ack.Wiped {
		t.Fatal("an old backup still counts as a takeover", ack.Error)
	}
	kept, _ := filepath.Glob(filepath.Join(d.Writer.StashDir, "*-previous-*", "originals", "auth.json.bak"))
	if len(kept) == 0 {
		t.Fatal("the originals are gone")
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

// restore is the only answer the command line has to a login it cannot place.
func TestRestoreCLIKeepsUnclearLogin(t *testing.T) {
	const unknown = `{"tokens":{"access_token":"x","refresh_token":"someone"}}`
	for _, mode := range []string{"share", "lease"} {
		for _, live := range []string{unknown, `{"OPENAI_API_KEY":"mine"}`, personalLogin, ""} {
			for _, planned := range []bool{false, true} {
				d := recoveryDaemon(t)
				msg := recoveryPush(mode)
				if _, err := d.applyPush(msg); err != nil {
					t.Fatal(err)
				}
				home := d.Writer.Homes[0]
				path := filepath.Join(home, "auth.json")
				if planned {
					d.Writer.beforeWrite = func(p string) error {
						if p == filepath.Join(home, managedMarkerFile) {
							return os.ErrPermission
						}
						return nil
					}
					if d.wipe(msg).Wiped || d.state.Cleanup == nil {
						t.Fatal("cleanup was not interrupted")
					}
				}
				if live == "" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					writeTestFile(t, path, live)
				}
				cli := func(act func(*Core) error) error {
					c, release, err := LockCLI(d.StateDir, "", d.Writer.Homes)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					return act(c)
				}
				// A run records the conflict first and points to restore.
				if err := cli((*Core).InitializeCLI); err != nil && !strings.Contains(err.Error(), "restore") {
					t.Fatal(mode, live, planned, err)
				}
				for range 2 {
					if err := cli((*Core).RestoreCLI); err != nil {
						t.Fatal(mode, live, planned, err)
					}
				}
				if err := cli((*Core).InitializeCLI); err != nil {
					t.Fatal("run is still blocked", mode, live, planned, err)
				}
				want := live
				if live == "" {
					want = personalLogin
				}
				wantFile(t, path, want)
				for _, h := range d.Writer.Homes {
					wantAbsent(t, filepath.Join(h, managedMarkerFile))
				}
				if mode == "share" {
					wantFile(t, filepath.Join(d.Writer.Homes[1], "auth.json"), personalLogin)
				}
				if live == unknown && mode == "lease" && NewDaemon("", nil, d.StateDir, d.Writer.Homes).state.PendingWipeAck != nil {
					t.Fatal("confirmed an unclear login")
				}
			}
		}
	}
}

// A rotation that never reached the server exists only in the local queue.
func TestRestoreCLIParksQueuedRotation(t *testing.T) {
	d := recoveryDaemon(t)
	if _, err := d.applyPush(recoveryPush("lease")); err != nil {
		t.Fatal(err)
	}
	d.state.Generation, d.state.LastRTHash = 2, hashToken("rotated")
	if err := d.saveLocalStateLocked(); err != nil {
		t.Fatal(err)
	}
	saveFixture(t, d.pendingPath(), hub.AgentMessage{Type: "rt_upload", GrantID: "lease", AccountID: "a", Generation: 2, AccessToken: "new", RefreshToken: "rotated"})
	path := filepath.Join(d.Writer.Homes[0], "auth.json")
	const own = `{"OPENAI_API_KEY":"mine"}`
	writeTestFile(t, path, own)
	for range 2 {
		c, release, err := LockCLI(d.StateDir, "", d.Writer.Homes)
		if err != nil {
			t.Fatal(err)
		}
		err = c.RestoreCLI()
		release()
		if err != nil {
			t.Fatal(err)
		}
		wantFile(t, path, own)
		after := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
		if after.offlinePark == nil || after.offlinePark.Tokens.RefreshToken != "rotated" || !after.state.OfflineWiped || after.state.GrantID != "lease" {
			t.Fatal("lost the only copy of the rotated lease", after.state)
		}
	}
}

func runCLI(t *testing.T, d *Daemon, act func(*Core) error) error {
	t.Helper()
	c, release, err := LockCLI(d.StateDir, "", d.Writer.Homes)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	return act(c)
}

// The server ordered the cleanup, it was interrupted, and an unclear login
// replaced the lease. The queue holds the only copy of the last rotation.
func TestUnclearPlanParksQueuedRotation(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("lease")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	d.state.Generation, d.state.LastRTHash = 2, hashToken("rotated")
	if err := d.saveLocalStateLocked(); err != nil {
		t.Fatal(err)
	}
	queued := hub.AgentMessage{Type: "rt_upload", GrantID: "lease", AccountID: "a", Generation: 2, AccessToken: "new", RefreshToken: "rotated"}
	d.pendingUpload = &queued
	saveFixture(t, d.pendingPath(), queued)
	home := d.Writer.Homes[0]
	d.Writer.beforeWrite = func(p string) error {
		if p == filepath.Join(home, managedMarkerFile) {
			return os.ErrPermission
		}
		return nil
	}
	if d.wipe(msg).Wiped || d.state.Cleanup == nil {
		t.Fatal("cleanup was not interrupted")
	}
	const unknown = `{"tokens":{"access_token":"x","refresh_token":"someone"}}`
	writeTestFile(t, filepath.Join(home, "auth.json"), unknown)
	if err := runCLI(t, d, (*Core).InitializeCLI); err == nil {
		t.Fatal("an unclear login needs a decision")
	}
	for range 2 {
		if err := runCLI(t, d, (*Core).RestoreCLI); err != nil {
			t.Fatal(err)
		}
		wantFile(t, filepath.Join(home, "auth.json"), unknown)
		after := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
		if after.offlinePark == nil || after.offlinePark.Tokens.RefreshToken != "rotated" || after.state.GrantID != "lease" || after.state.Cleanup != nil || after.state.PendingWipeAck != nil {
			t.Fatal("lost the queued rotation or confirmed it", after.state)
		}
	}
	if err := runCLI(t, d, (*Core).InitializeCLI); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreCLIResumesHalfRestoredLease(t *testing.T) {
	for _, live := range []string{"", personalLogin} {
		for _, config := range []string{"", "model = 'mine'\ncli_auth_credentials_store = \"file\"\n"} {
			d := recoveryDaemon(t)
			if _, err := d.applyPush(recoveryPush("lease")); err != nil {
				t.Fatal(err)
			}
			home := d.Writer.Homes[0]
			path := filepath.Join(home, "auth.json")
			if live == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, path, live)
			}
			if config != "" {
				writeTestFile(t, filepath.Join(home, "config.toml"), config)
			}
			// Windows has no read-only directories, so refuse the write itself.
			backup := filepath.Join(d.Writer.homeStashDir(home), "auth.json.bak")
			if err := runCLI(t, d, func(c *Core) error {
				c.beforeWrite = func(p string) error {
					if p == backup {
						return os.ErrPermission
					}
					return nil
				}
				return c.RestoreCLI()
			}); !errors.Is(err, os.ErrPermission) {
				t.Fatal("restore was not interrupted", err)
			}
			if _, err := os.Stat(filepath.Join(home, managedMarkerFile)); err != nil {
				t.Fatal("restore was finished", err)
			}
			for _, act := range []func(*Core) error{(*Core).RestoreCLI, (*Core).RestoreCLI, (*Core).InitializeCLI} {
				if err := runCLI(t, d, act); err != nil {
					t.Fatal(live, config, err)
				}
			}
			wantFile(t, path, personalLogin)
			wantAbsent(t, filepath.Join(home, managedMarkerFile))
		}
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

// A return that can never finish must not block the computer, and stopping
// must not report it as done.
func TestPendingReturnWithoutLeaseIsNeverConfirmed(t *testing.T) {
	d := recoveryDaemon(t)
	if _, err := d.applyPush(recoveryPush("lease")); err != nil {
		t.Fatal(err)
	}
	saveFixture(t, filepath.Join(d.StateDir, "lifecycle.json"), Lifecycle{Version: 1, Intent: "stopped", Conflicts: map[string]HomeConflict{}, Baselines: map[string]HomeBaseline{},
		PendingReturn: &PendingReturn{DeviceID: "dev", GrantID: "lease", AccountID: "a", Stage: "uploading", Reason: "user_return", ReceiptStatus: "unknown"}})
	const unknown = `{"tokens":{"access_token":"x","refresh_token":"someone"}}`
	writeTestFile(t, filepath.Join(d.Writer.Homes[0], "auth.json"), unknown)
	for i := range 2 {
		if err := runCLI(t, d, func(c *Core) error {
			err := c.RestoreCLI()
			if c.life.PendingReturn != nil || c.LeaseGone() != (i == 0) {
				t.Fatal(i, c.life.PendingReturn, c.LeaseGone())
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	c, _ := newTestCore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	c.life.PendingReturn = &PendingReturn{DeviceID: c.cfg.DeviceID, GrantID: "lease", AccountID: "a", Stage: "uploading", Reason: "stop", ReceiptStatus: "unknown"}
	if err := c.saveLife(); err != nil {
		t.Fatal(err)
	}
	startCore(t, c)
	res, err := c.stopHosting(t.Context(), "", "stop", false)
	if err != nil || res.CloudReturned || c.life.PendingReturn == nil {
		t.Fatal("a stop receipt was taken for a returned lease", res, err)
	}
}

func TestReceiptReportsRestoredBackup(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		for _, signOut := range []bool{false, true} {
			d := recoveryDaemon(t)
			d = NewDaemon("", nil, d.StateDir, d.Writer.Homes[:1])
			d.Desktop = nil
			msg := recoveryPush(mode)
			if _, err := d.applyPush(msg); err != nil {
				t.Fatal(err)
			}
			home := d.Writer.Homes[0]
			writeTestFile(t, filepath.Join(home, "auth.json"), `{"OPENAI_API_KEY":"mine"}`)
			d.Writer.beforeWrite = func(p string) error {
				if p == filepath.Join(home, managedMarkerFile) {
					return os.ErrPermission
				}
				return nil
			}
			if d.wipe(msg).Wiped || d.state.Cleanup == nil {
				t.Fatal("cleanup was not interrupted")
			}
			d.Writer.beforeWrite = nil
			if signOut {
				if err := os.Remove(filepath.Join(home, "auth.json")); err != nil {
					t.Fatal(err)
				}
			}
			if ack := d.wipe(msg); !ack.Wiped || ack.RestoredBackup != signOut {
				t.Fatal(mode, signOut, ack)
			}
		}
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

// Interrupt every write of a cleanup or an explicit restore, let the person
// change the login in between, and require that restore always finishes, keeps
// what they signed in with, and never drops an unconfirmed lease rotation.
func TestRestoreCLIAfterEveryInterruption(t *testing.T) {
	const unknown = `{"tokens":{"access_token":"x","refresh_token":"someone"}}`
	const own = `{"OPENAI_API_KEY":"mine"}`
	const managed, same = "managed", "same"
	// The leased account with tokens nobody recorded, perhaps a rotation.
	similar := string(personalAuthJSON(t, "lease@test", "ws", "other-at", "other-rt"))
	rotated := string(personalAuthJSON(t, "lease@test", "ws", "new", "rotated"))
	var lease CodexAuthFile
	if err := json.Unmarshal(personalAuthJSON(t, "lease@test", "ws", "at", "fixture"), &lease); err != nil {
		t.Fatal(err)
	}
	put := func(path, live string) {
		if live == "" {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		} else if live != managed && live != same {
			writeTestFile(t, path, live)
		}
	}
	// Every case waits for the disk many times. ACCTS_FULL_MATRIX=1 runs all of
	// them, otherwise an even sample.
	full := os.Getenv("ACCTS_FULL_MATRIX") == "1"
	cases, combo, start := 0, 0, time.Now()
	for _, mode := range []string{"share", "lease", "queued", "reparked"} {
		for _, first := range []string{managed, unknown, similar, own, personalLogin, ""} {
			for _, action := range []string{"wipe", "restore", "run", "offline"} {
				for _, then := range []string{same, similar, own, personalLogin, ""} {
					// Putting a copy of the parked tokens back by hand is no sign-in.
					if combo++; !full && combo%11 != 0 || action == "offline" && first == similar && then == similar {
						continue
					}
					for fail := 1; ; fail++ {
						cases++
						name := strings.Join([]string{mode, first, action, then}, " | ")
						d := recoveryDaemon(t)
						grant := "lease"
						if mode == "share" {
							grant = mode
						}
						msg := recoveryPush(grant)
						msg.IDToken, msg.ChatGPTAccountID, msg.ChatGPTUserID = lease.Tokens.IDToken, "ws", "user-ws"
						if _, err := d.applyPush(msg); err != nil {
							t.Fatal(err)
						}
						path := filepath.Join(d.Writer.Homes[0], "auth.json")
						if mode == "reparked" {
							// An earlier offline cleanup parked and then failed.
							old := OfflinePark{GrantID: "lease", AccountID: "a", Generation: 1, ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws", Tokens: lease.Tokens}
							d.offlinePark = &old
							saveFixture(t, d.offlineParkPath(), old)
						}
						if mode == "queued" || mode == "reparked" {
							queued := hub.AgentMessage{Type: "rt_upload", GrantID: "lease", AccountID: "a", Generation: 2, IDToken: msg.IDToken, ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws", AccessToken: "new", RefreshToken: "rotated"}
							writeTestFile(t, path, rotated)
							d.state.Generation, d.state.LastRTHash, d.pendingUpload = 2, hashToken("rotated"), &queued
							if err := d.saveLocalStateLocked(); err != nil {
								t.Fatal(err)
							}
							saveFixture(t, d.pendingPath(), queued)
						}
						put(path, first)
						step := 0
						hook := func(string) error {
							if step++; step == fail {
								return os.ErrPermission
							}
							return nil
						}
						confirmed := false
						switch action {
						case "wipe":
							d.Writer.beforeWrite = hook
							confirmed = d.wipe(msg).Wiped
						case "offline":
							d.Writer.beforeWrite = hook
							_ = d.PrepareShutdown()
						default:
							_ = runCLI(t, d, func(c *Core) error {
								c.beforeWrite = hook
								if action == "run" {
									return c.InitializeCLI()
								}
								return c.RestoreCLI()
							})
						}
						interrupted := step >= fail
						now := readOptional(t, path)
						put(path, then)
						want := now
						if then != same {
							want = then
						}
						for _, act := range []func(*Core) error{(*Core).RestoreCLI, (*Core).RestoreCLI, (*Core).InitializeCLI} {
							if NewDaemon("", nil, d.StateDir, d.Writer.Homes).loadErr != nil {
								t.Fatal(name, fail, readOptional(t, d.stateFilePath()))
							}
							if err := runCLI(t, d, act); err != nil {
								t.Fatal(name, fail, err)
							}
						}
						got := readOptional(t, path)
						if want == similar && parkedToken(d) == "other-rt" && got == personalLogin {
							want = got // taken for a rotation of the lease and parked
						}
						if want == unknown || want == similar || want == own || want == personalLogin {
							if got != want {
								t.Fatal(name, fail, "lost the login", want, got)
							}
						} else if got != personalLogin && got != "" {
							t.Fatal(name, fail, "left", got)
						}
						for _, h := range d.Writer.Homes {
							wantAbsent(t, filepath.Join(h, managedMarkerFile))
						}
						if grant == "share" {
							wantFile(t, filepath.Join(d.Writer.Homes[1], "auth.json"), personalLogin)
						}
						after := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
						for p := after.state.PendingWipeAck; p != nil; p = p.Previous {
							confirmed = confirmed || p.GrantID == grant
						}
						if (mode == "queued" || mode == "reparked") && !confirmed && parkedToken(d) != "rotated" && parkedToken(d) != "other-rt" {
							t.Fatal(name, fail, "lost the queued rotation")
						}
						if mode == "lease" && first == managed && then == same && !confirmed && after.offlinePark == nil {
							t.Fatal(name, fail, "lost the lease")
						}
						if !interrupted {
							break
						}
					}
				}
			}
		}
	}
	t.Log(cases, "interruptions in", time.Since(start))
}

func parkedToken(d *Daemon) string {
	if p := NewDaemon("", nil, d.StateDir, d.Writer.Homes).offlinePark; p != nil {
		return p.Tokens.RefreshToken
	}
	return ""
}

func readOptional(t *testing.T, path string) string {
	t.Helper()
	raw, err := readOptionalFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRestoreCLIWaitsForMovedLeaseDirectory(t *testing.T) {
	d := recoveryDaemon(t)
	msg := recoveryPush("lease")
	if _, err := d.applyPush(msg); err != nil {
		t.Fatal(err)
	}
	home := d.Writer.Homes[0]
	if err := os.Rename(home, home+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := runCLI(t, d, (*Core).RestoreCLI); err == nil || !strings.Contains(err.Error(), home) {
		t.Fatal("a hosted login in a moved directory was forgotten", err)
	}
	if NewDaemon("", nil, d.StateDir, d.Writer.Homes).state.GrantID != "lease" {
		t.Fatal("dropped the grant")
	}
	// Left out of the arguments, the directory must still be missed.
	other := NewDaemon("", nil, d.StateDir, d.Writer.Homes[1:])
	if err := runCLI(t, other, (*Core).RestoreCLI); err == nil {
		t.Fatal("a hosted login in an unlisted directory was forgotten")
	}
	const own = `{"OPENAI_API_KEY":"mine"}`
	writeTestFile(t, filepath.Join(home, "auth.json"), own)
	for _, act := range []func(*Core) error{(*Core).RestoreCLI, (*Core).InitializeCLI} {
		if err := runCLI(t, d, act); err != nil {
			t.Fatal("no way out after the directory was deleted", err)
		}
	}
	wantFile(t, filepath.Join(home, "auth.json"), own)
}

// The server confirmed the return and the process ended while the private
// copy was being retired.
func TestConfirmedReturnFinishesAfterCrash(t *testing.T) {
	for _, act := range []func(*Core) error{(*Core).InitializeCLI, (*Core).RestoreCLI} {
		d := recoveryDaemon(t)
		saveFixture(t, d.stateFilePath(), LocalState{GrantID: "lease", AccountID: "a", Mode: "lease", Generation: 1, LastRTHash: hashToken("fixture"), OfflineWiped: true})
		saveFixture(t, filepath.Join(d.StateDir, "lifecycle.json"), Lifecycle{Version: 1, Intent: "stopped", Conflicts: map[string]HomeConflict{}, Baselines: map[string]HomeBaseline{},
			PendingReturn: &PendingReturn{GrantID: "lease", AccountID: "a", Stage: "confirming", FinalGeneration: 1, Reason: "user_return", ReceiptStatus: "returned"}})
		if err := runCLI(t, d, func(c *Core) error {
			err := act(c)
			if c.life.PendingReturn != nil || c.LeaseGone() {
				t.Fatal("a confirmed return was reported as lost", c.life.PendingReturn, c.LeaseGone())
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if NewDaemon("", nil, d.StateDir, d.Writer.Homes).state.GrantID != "" {
			t.Fatal("the returned grant is still recorded")
		}
	}
}
