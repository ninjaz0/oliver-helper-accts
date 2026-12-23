package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type cleanupPlan struct {
	Offline  bool              `json:"offline,omitempty"`
	Homes    map[string]string `json:"homes"`
	Restored bool              `json:"restoredBackup"`
	// Homes whose saved original goes back, for an accurate receipt.
	Backups map[string]bool `json:"backups,omitempty"`
}

type loginKind int

const (
	loginManaged loginKind = iota
	loginPersonal
	loginUnclear
)

// classifyLogin decides whose login is in a marked home. A share is always
// written with the placeholder token, so anything else there is the person's
// own. A lease holds a real token that Codex rotates by itself: only another
// identity, or none, proves that a person replaced it.
func classifyLogin(m *ManagedMarker, live []byte, st LocalState) loginKind {
	if m.ownsAuth(live) || isProvenOwnedByGrant(m, live, st) || leftoverLogin(live, st) {
		return loginManaged
	}
	var doc CodexAuthFile
	if m.Mode == "share" || json.Unmarshal(live, &doc) != nil || doc.Tokens.RefreshToken == "" && doc.Tokens.AccessToken == "" {
		return loginPersonal
	}
	if _, ui, account, ok := personalIdentity(live); ok &&
		(m.ChatGPTUserID != "" && ui.ChatGPTUserID != "" && m.ChatGPTUserID != ui.ChatGPTUserID || m.ChatGPTAccountID != "" && account != "" && m.ChatGPTAccountID != account) {
		return loginPersonal
	}
	return loginUnclear
}

// classify also knows the parked copy. Codex rotates a lease by itself, so a
// login that was just parked as the lease must not stay in use as well.
func (d *Daemon) classify(m *ManagedMarker, live []byte) loginKind {
	var doc CodexAuthFile
	if d.hasPark() && m.Mode == "lease" && json.Unmarshal(live, &doc) == nil && doc.Tokens.RefreshToken == d.offlinePark.Tokens.RefreshToken {
		return loginManaged
	}
	return classifyLogin(m, live, d.state)
}

// leftoverLogin recognizes a managed login by its token alone.
func leftoverLogin(raw []byte, st LocalState) bool {
	var doc CodexAuthFile
	return json.Unmarshal(raw, &doc) == nil && doc.Tokens.RefreshToken != "" &&
		(doc.Tokens.RefreshToken == vault.PlaceholderRefreshToken || hashToken(doc.Tokens.RefreshToken) == st.LastRTHash)
}

func verifyRestored(home string, m *ManagedMarker) error {
	if _, err := ReadMarker(home); !errors.Is(err, os.ErrNotExist) {
		return errors.New(changedLogin)
	}
	live, err := readOptionalFile(filepath.Join(home, "auth.json"))
	if err != nil {
		return err
	}
	if m.Version == 1 && optionalSHA(live) != m.OriginalAuthSHA || m.ownsAuth(live) {
		return errors.New(changedLogin)
	}
	return nil
}

// Save the expected personal file (including absence) before the first
// marker can disappear. The last rename may fail after every home is clean.
func (d *Daemon) cleanHomes(grant string, offline bool) (bool, error) {
	st := &d.state
	if grant != "" && grant != st.GrantID || st.GrantID == "" {
		return d.Writer.WipeAndRestoreForGrant(grant)
	}
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	if err := checkVolumes(d.Writer.Homes); err != nil {
		return false, err
	}
	if err := d.checkManagedHomes(); err != nil {
		return false, err
	}
	plan := st.Cleanup
	if plan == nil {
		plan = &cleanupPlan{Offline: offline, Homes: map[string]string{}, Backups: map[string]bool{}, Restored: st.RestoredBackup}
		for _, home := range d.Writer.Homes {
			m, err := ReadMarker(home)
			if errors.Is(err, os.ErrNotExist) {
				if slices.Contains(d.Writer.TargetHomes(st.Mode), home) {
					if !st.OfflineWiped && !st.ReturnWiped && !st.PausedCloud {
						return false, errors.New(changedLogin)
					}
					raw, e := readOptionalFile(filepath.Join(home, "auth.json"))
					if e != nil {
						return false, e
					}
					if leftoverLogin(raw, *st) {
						return false, errors.New(changedLogin)
					}
					plan.Homes[home] = optionalSHA(raw)
				}
				continue
			}
			if err != nil {
				return false, err
			}
			if m.GrantID != st.GrantID || m.AccountID != st.AccountID || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 {
				return false, errors.New(changedLogin)
			}
			saved, e := readOptionalFile(filepath.Join(d.Writer.homeStashDir(home), "auth.json.bak"))
			if e != nil {
				return false, e
			}
			live, e := readOptionalFile(filepath.Join(home, "auth.json"))
			if e != nil {
				return false, e
			}
			// Do not turn an unexplained absence into permission to restore
			// simply by writing a new cleanup plan.
			if live == nil && saved != nil && m.Phase != phaseRestoring {
				return false, errors.New(changedLogin)
			}
			// Decide before the plan is saved. A stored plan that can never
			// complete would block every later command.
			if live != nil && optionalSHA(live) != optionalSHA(saved) {
				switch d.classify(m, live) {
				case loginPersonal:
					plan.Homes[home] = optionalSHA(live)
					continue
				case loginUnclear:
					return false, errors.New(changedLogin)
				}
			}
			if m.Version == 1 && m.OriginalAuthSHA != optionalSHA(saved) {
				return false, errors.New(changedLogin)
			}
			if saved != nil && m.ownsAuth(saved) {
				return false, errors.New(changedLogin)
			}
			plan.Homes[home] = optionalSHA(saved)
			if saved != nil {
				plan.Backups[home] = true
			}
		}
		st.Cleanup = plan
		if err := d.saveLocalStateLocked(); err != nil {
			st.Cleanup = nil
			return false, err
		}
	}
	if plan.Backups == nil {
		plan.Backups = map[string]bool{}
	}
	for home := range plan.Homes {
		if !slices.Contains(d.Writer.Homes, home) {
			return false, errors.New(changedLogin)
		}
	}
	for _, home := range d.Writer.TargetHomes(st.Mode) {
		if _, ok := plan.Homes[home]; !ok {
			return false, errors.New(changedLogin)
		}
	}
	for _, home := range d.Writer.Homes {
		expected, ok := plan.Homes[home]
		if !ok {
			continue
		}
		m, err := ReadMarker(home)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if m.ManagedBy != managedBy || m.GrantID != st.GrantID || m.AccountID != st.AccountID || m.Version < 0 || m.Version > 1 {
			return false, errors.New(changedLogin)
		}
		saved, e := readOptionalFile(filepath.Join(d.Writer.homeStashDir(home), "auth.json.bak"))
		if e != nil {
			return false, e
		}
		live, e := readOptionalFile(filepath.Join(home, "auth.json"))
		if e != nil {
			return false, e
		}
		if live != nil && optionalSHA(live) != expected && optionalSHA(live) != optionalSHA(saved) {
			kind := d.classify(m, live)
			if kind == loginUnclear {
				return false, errors.New(changedLogin)
			}
			if kind != loginManaged {
				// Signed in after the plan was saved.
				plan.Homes[home], expected = optionalSHA(live), optionalSHA(live)
				if saved != nil {
					delete(plan.Backups, home)
				}
				if err := d.saveLocalStateLocked(); err != nil {
					return false, err
				}
			}
		}
		// The person signed out, put the original back, or went back to the
		// lease after the plan was saved. The original belongs here now.
		if original := optionalSHA(saved); expected != original && (live == nil || optionalSHA(live) == original || optionalSHA(live) != expected && d.classify(m, live) == loginManaged) &&
			(m.Version == 0 || m.OriginalAuthSHA == original || m.Phase == phaseRestoring) && (saved == nil || !m.ownsAuth(saved)) {
			plan.Homes[home], expected = original, original
			if saved != nil {
				plan.Backups[home] = true
			}
			if err := d.saveLocalStateLocked(); err != nil {
				return false, err
			}
		}
		personal := live != nil && optionalSHA(live) == expected
		if live != nil && !personal {
			m.AuthSHA256 = optionalSHA(live)
		}
		if !personal && optionalSHA(saved) != expected {
			return false, errors.New(changedLogin)
		}
		if live == nil && saved != nil {
			// The durable cleanup plan predates the sign-out, even if the
			// restoring marker never reached disk. Require a verified backup
			// and a still-absent destination in restoreHome.
			m.Phase, m.AuthSHA256 = phaseRestoring, ""
		}
		if _, err = d.Writer.restoreHome(home, m); err != nil {
			return false, err
		}
	}
	for home, expected := range plan.Homes {
		if err := verifyRestored(home, &ManagedMarker{Version: 1, OriginalAuthSHA: expected}); err != nil {
			// The home was restored earlier and the person signed in since.
			raw, e := readOptionalFile(filepath.Join(home, "auth.json"))
			if _, m := ReadMarker(home); e != nil || !errors.Is(m, os.ErrNotExist) || leftoverLogin(raw, *st) {
				return false, err
			}
		}
	}
	return plan.Restored || len(plan.Backups) > 0, nil
}

func validState(st LocalState) bool {
	if st.Generation < 0 || st.DeviceSeq < 0 || st.ReturnUploadedGen < 0 {
		return false
	}
	if st.GrantID != "" && (strings.TrimSpace(st.AccountID) == "" || st.Mode != "share" && st.Mode != "lease") || st.GrantID == "" && (st.AccountID != "" || st.Mode != "" || st.Cleanup != nil) {
		return false
	}
	if st.Cleanup != nil && (len(st.Cleanup.Homes) == 0 || st.GrantID == "") {
		return false
	}
	return true
}

func (d *Daemon) resumeCleanup() error {
	plan := d.state.Cleanup
	if plan == nil {
		return nil
	}
	if plan.Offline {
		return d.performOfflineWipeLocked("已完成上次暂清", true)
	}
	restored, err := d.guardedCleanup(d.state.GrantID)
	if err != nil {
		return err
	}
	if d.state.Returning {
		d.state.ReturnWiped = true
		d.state.RestoredBackup = restored
		return d.saveLocalStateLocked()
	}
	return d.clearState()
}

func (d *Daemon) hasPark() bool {
	p := d.offlinePark
	return p != nil && p.GrantID == d.state.GrantID && p.AccountID == d.state.AccountID && strings.TrimSpace(p.Tokens.RefreshToken) != ""
}

// liveLeaseNewer reports a lease in the login directory that differs from the
// parked copy. It is judged by the leased identity, so a personal login never
// counts.
func (d *Daemon) liveLeaseNewer() bool {
	m, err := d.Writer.ReadPrimaryMarker()
	if err != nil || m.Phase != phaseManaged || m.GrantID != d.state.GrantID {
		return false
	}
	raw, err := readOptionalFile(filepath.Join(d.Writer.PrimaryHome(), "auth.json"))
	var doc CodexAuthFile
	return err == nil && m.matchesLease(raw) && json.Unmarshal(raw, &doc) == nil && doc.Tokens.RefreshToken != "" && doc.Tokens.RefreshToken != d.offlinePark.Tokens.RefreshToken
}

// parkQueued keeps a rotation that never reached the server. The queue is the
// only copy once the lease has left the login directory.
func (d *Daemon) parkQueued() (bool, error) {
	st, p := d.state, d.pendingUpload
	if st.Mode != "lease" || st.GrantID == "" {
		return false, nil
	}
	parked := d.hasPark()
	if p == nil || p.GrantID != st.GrantID || p.AccountID != st.AccountID || p.RefreshToken == "" || hashToken(p.RefreshToken) != st.LastRTHash {
		return parked, nil
	}
	// A cleanup that failed after parking lets the lease rotate once more.
	if parked && p.Generation <= d.offlinePark.Generation {
		return true, nil
	}
	park := OfflinePark{GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation, ChatGPTAccountID: p.ChatGPTAccountID, ChatGPTUserID: p.ChatGPTUserID, ATExpiresAt: p.ATExpiresAt, ParkedAt: d.now().UTC().Format(time.RFC3339),
		Tokens: CodexAuthTokens{IDToken: p.IDToken, AccessToken: p.AccessToken, RefreshToken: p.RefreshToken, AccountID: p.ChatGPTAccountID}}
	raw, err := json.Marshal(park)
	if err == nil {
		err = atomicWriteFile(d.offlineParkPath(), raw, 0600)
	}
	if err != nil {
		return false, errors.New("无法安全暂存独占登录，已保留现场")
	}
	d.offlinePark = &park
	return true, nil
}

func (w *CodexWriter) homesDigest(mode string) string {
	raw, _ := json.Marshal(w.TargetHomes(mode))
	return fileSHA256(raw)
}
func (d *Daemon) checkManagedHomes() error {
	if d.state.ManagedHomesSHA != "" && !d.state.OfflineWiped && d.state.ManagedHomesSHA != d.Writer.homesDigest(d.state.Mode) {
		return errors.New("托管目录已变化，请按原目录重试")
	}
	return d.Writer.checkPendingPush()
}
