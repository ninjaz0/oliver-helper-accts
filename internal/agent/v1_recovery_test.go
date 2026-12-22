package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

func recoveryDaemon(t *testing.T) *Daemon {
	t.Helper()
	d := NewDaemon("", nil, t.TempDir(), []string{t.TempDir(), t.TempDir()})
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
