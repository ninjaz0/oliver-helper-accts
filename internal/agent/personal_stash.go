package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const personalStashVersion = 1

// PersonalSlotMeta is the sanitized, zero-token summary of one local personal ChatGPT login.
type PersonalSlotMeta struct {
	ID               string `json:"id"`
	Email            string `json:"email"`
	PlanType         string `json:"planType"`
	ChatGPTAccountID string `json:"chatgptAccountId"`
	ChatGPTUserID    string `json:"chatgptUserId"`
	UpdatedAt        string `json:"updatedAt"`
	IsActiveOnDisk   bool   `json:"isActiveOnDisk"`
}

type personalSlotEntry struct {
	ID               string          `json:"id"`
	Email            string          `json:"email"`
	PlanType         string          `json:"planType"`
	ChatGPTAccountID string          `json:"chatgptAccountId"`
	ChatGPTUserID    string          `json:"chatgptUserId"`
	UpdatedAt        string          `json:"updatedAt"`
	RawAuth          json.RawMessage `json:"rawAuth"`
}

type personalStashFile struct {
	Version               int                 `json:"version"`
	LastActiveSlotID      string              `json:"lastActiveSlotId,omitempty"`
	DismissedLegacyHashes []string            `json:"dismissedLegacyHashes,omitempty"`
	Slots                 []personalSlotEntry `json:"slots"`
}

// PersonalStash manages multi-slot local personal ChatGPT logins strictly on disk (0600).
// Personal credentials never leave the local machine and are never sent to the Control Plane.
type PersonalStash struct {
	path     string
	stateDir string
}

func NewPersonalStash(stateDir string) *PersonalStash {
	return &PersonalStash{path: filepath.Join(stateDir, "personal-stash.json"), stateDir: stateDir}
}

// PersonalSync is the sanitized result of one automatic personal-login scan.
type PersonalSync struct {
	Slots    []PersonalSlotMeta
	ActiveID string
	Added    []PersonalSlotMeta // Slots discovered for the first time during this scan.
}

// personalIdentity derives the composite account identity key matching CC Switch's workspace isolation:
// <user_id>|account:<chatgpt_account_id>, rejecting conflicting outer/JWT identity claims.
func personalIdentity(raw []byte) (slotID string, ui oauth.UserInfo, accountID string, ok bool) {
	var doc CodexAuthFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", ui, "", false
	}
	rt := strings.TrimSpace(doc.Tokens.RefreshToken)
	at := strings.TrimSpace(doc.Tokens.AccessToken)
	if rt == vault.PlaceholderRefreshToken || (rt == "" && at == "") {
		return "", ui, "", false
	}
	uiID := oauth.ExtractUserInfo(doc.Tokens.IDToken, "")
	uiAT := oauth.ExtractUserInfo("", doc.Tokens.AccessToken)
	// Reject contradictory identity claims across ID token, access token, and outer account_id.
	if uiID.ChatGPTAccountID != "" && uiAT.ChatGPTAccountID != "" && uiID.ChatGPTAccountID != uiAT.ChatGPTAccountID {
		return "", ui, "", false
	}
	if uiID.ChatGPTUserID != "" && uiAT.ChatGPTUserID != "" && uiID.ChatGPTUserID != uiAT.ChatGPTUserID {
		return "", ui, "", false
	}
	ui = oauth.ExtractUserInfo(doc.Tokens.IDToken, doc.Tokens.AccessToken)
	outerAcc := strings.TrimSpace(doc.Tokens.AccountID)
	jwtAcc := strings.TrimSpace(ui.ChatGPTAccountID)
	if outerAcc != "" && jwtAcc != "" && outerAcc != jwtAcc {
		return "", ui, "", false
	}
	accountID = firstStr(jwtAcc, outerAcc)
	userID := strings.TrimSpace(ui.ChatGPTUserID)
	switch {
	case userID != "" && accountID != "":
		slotID = userID + "|account:" + accountID
	case accountID != "":
		slotID = "account:" + accountID
	case userID != "":
		slotID = "user:" + userID
	case strings.TrimSpace(ui.Email) != "":
		slotID = "email:" + strings.ToLower(strings.TrimSpace(ui.Email))
	default:
		slotID = "hash:" + fileSHA256(raw)[:16]
	}
	return slotID, ui, accountID, true
}

func isSuspectedManagedAuth(raw []byte, st LocalState, hasPending bool) bool {
	_, ui, accID, ok := personalIdentity(raw)
	if !ok {
		return true
	}
	if (st.Mode != store.GrantLease || st.GrantID == "") && !hasPending {
		return false
	}
	if st.ChatGPTAccountID == "" && st.ChatGPTUserID == "" {
		return true
	}
	accMatch := st.ChatGPTAccountID == "" || accID == "" || accID == st.ChatGPTAccountID
	userMatch := st.ChatGPTUserID == "" || ui.ChatGPTUserID == "" || ui.ChatGPTUserID == st.ChatGPTUserID
	return accMatch && userMatch
}

var errNotChatGPTLogin = errors.New("当前 auth.json 非 ChatGPT 登录格式，为防丢失已停止覆盖")

// canSaveCurrent reports whether the login a switch would replace can be kept
// as a personal account. While hosting that is the backup, not the live file.
// Only a ChatGPT login can: an API key has no place in the list, so nobody
// could bring it back. Asked before anything is stopped for the switch.
func (ps *PersonalStash) canSaveCurrent(w *CodexWriter) error {
	home := w.PrimaryHome()
	if home == "" {
		return nil
	}
	path := filepath.Join(home, "auth.json")
	if m, err := ReadMarker(home); err == nil && m.ManagedBy == managedBy {
		path = filepath.Join(w.homeStashDir(home), "auth.json.bak")
	}
	raw, err := readOptionalFile(path)
	if err != nil || raw == nil {
		return err
	}
	if _, _, _, ok := personalIdentity(raw); !ok {
		return errNotChatGPTLogin
	}
	return nil
}

// isManagedRefreshToken reports whether live auth carries a refresh token the agent knows as managed:
// the current grant's last RT, a queued pending upload, or an offline-parked lease. This holds even if
// in-memory daemon state is stale or the managed marker was removed externally.
func (ps *PersonalStash) isManagedRefreshToken(raw []byte, st LocalState) bool {
	var doc CodexAuthFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	rt := strings.TrimSpace(doc.Tokens.RefreshToken)
	if rt == "" {
		return false
	}
	h := hashToken(rt)
	if st.LastRTHash != "" && h == st.LastRTHash {
		return true
	}
	if ps.stateDir == "" {
		return false
	}
	if pendRaw, err := readOptionalFile(filepath.Join(ps.stateDir, "pending-upload.json")); err != nil {
		return true // Unreadable queue: fail closed.
	} else if pendRaw != nil {
		var p hub.AgentMessage
		if json.Unmarshal(pendRaw, &p) != nil || hashToken(strings.TrimSpace(p.RefreshToken)) == h {
			return true
		}
	}
	if parkRaw, err := readOptionalFile(filepath.Join(ps.stateDir, "offline-park.json")); err != nil {
		return true
	} else if parkRaw != nil {
		var park OfflinePark
		if json.Unmarshal(parkRaw, &park) != nil || hashToken(strings.TrimSpace(park.Tokens.RefreshToken)) == h {
			return true
		}
	}
	return false
}

func (ps *PersonalStash) loadLocked() (*personalStashFile, error) {
	raw, err := readOptionalFile(ps.path)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return &personalStashFile{Version: personalStashVersion, Slots: []personalSlotEntry{}}, nil
	}
	var f personalStashFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析本机账号暂存文件失败: %w", err)
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || f.Version != 0 && f.Version != personalStashVersion {
		return nil, errors.New(badState)
	}
	if f.Version == 0 {
		f.Version = personalStashVersion
	}
	if f.Slots == nil {
		f.Slots = []personalSlotEntry{}
	}
	return &f, nil
}

func (ps *PersonalStash) saveLocked(f *personalStashFile) error {
	f.Version = personalStashVersion
	sort.Slice(f.Slots, func(i, j int) bool {
		if f.Slots[i].Email != f.Slots[j].Email {
			return f.Slots[i].Email < f.Slots[j].Email
		}
		return f.Slots[i].ID < f.Slots[j].ID
	})
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(ps.path, append(raw, '\n'), 0600)
}

func upsertSlotEntry(f *personalStashFile, raw []byte, now string) (string, bool) {
	slotID, ui, accID, ok := personalIdentity(raw)
	if !ok {
		return "", false
	}
	trimmed := bytes.TrimSpace(raw)
	entry := personalSlotEntry{
		ID:               slotID,
		Email:            strings.TrimSpace(ui.Email),
		PlanType:         strings.TrimSpace(ui.PlanType),
		ChatGPTAccountID: accID,
		ChatGPTUserID:    strings.TrimSpace(ui.ChatGPTUserID),
		UpdatedAt:        now,
		RawAuth:          append(json.RawMessage(nil), trimmed...),
	}
	for i := range f.Slots {
		if f.Slots[i].ID == slotID {
			if entry.Email == "" {
				entry.Email = f.Slots[i].Email
			}
			if entry.PlanType == "" {
				entry.PlanType = f.Slots[i].PlanType
			}
			if bytes.Equal(bytes.TrimSpace(f.Slots[i].RawAuth), trimmed) &&
				f.Slots[i].Email == entry.Email &&
				f.Slots[i].PlanType == entry.PlanType {
				return slotID, false
			}
			f.Slots[i] = entry
			return slotID, true
		}
	}
	f.Slots = append(f.Slots, entry)
	return slotID, true
}

// seedFromLegacyBackupLocked imports a pre-existing single-slot auth.json.bak into personal-stash.json
// unless that exact backup was explicitly removed by the user.
func (ps *PersonalStash) seedFromLegacyBackupLocked(f *personalStashFile, w *CodexWriter) bool {
	if w == nil || w.PrimaryHome() == "" {
		return false
	}
	bakPath := filepath.Join(w.homeStashDir(w.PrimaryHome()), "auth.json.bak")
	raw, err := readOptionalFile(bakPath)
	if err != nil || raw == nil {
		return false
	}
	if slices.Contains(f.DismissedLegacyHashes, fileSHA256(raw)) {
		return false
	}
	slotID, _, _, ok := personalIdentity(raw)
	if !ok {
		return false
	}
	for _, s := range f.Slots {
		if s.ID == slotID {
			return false
		}
	}
	_, changed := upsertSlotEntry(f, raw, time.Now().UTC().Format(time.RFC3339))
	return changed
}

// HasSlot checks whether slotID exists in personal-stash.json (or legacy seed) before executing a switch.
func (ps *PersonalStash) HasSlot(w *CodexWriter, slotID string) bool {
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return false
	}
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	f, err := ps.loadLocked()
	if err != nil {
		return false
	}
	ps.seedFromLegacyBackupLocked(f, w)
	for _, s := range f.Slots {
		if s.ID == slotID {
			return true
		}
	}
	return false
}

// SyncAndList scans the primary CODEX_HOME without ever touching or capturing managed credentials,
// automatically adopts any live personal login (including rotated personal RTs), respects explicit
// personal logout, and returns sanitized slot metadata. It only reads auth.json and the legacy
// auth.json.bak; it never reads the macOS Keychain.
func (ps *PersonalStash) SyncAndList(w *CodexWriter, managedState LocalState, hasPending bool) (PersonalSync, error) {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	return ps.syncAndListLocked(w, managedState, hasPending)
}

func (ps *PersonalStash) syncAndListLocked(w *CodexWriter, managedState LocalState, hasPending bool) (PersonalSync, error) {
	f, err := ps.loadLocked()
	if err != nil {
		return PersonalSync{}, err
	}
	known := make(map[string]bool, len(f.Slots))
	for _, s := range f.Slots {
		known[s.ID] = true
	}
	dirty := ps.seedFromLegacyBackupLocked(f, w)
	activeID := ""
	now := time.Now().UTC().Format(time.RFC3339)

	if w != nil && w.PrimaryHome() != "" {
		home := w.PrimaryHome()
		m, mErr := ReadMarker(home)
		markerCorrupted := mErr != nil && !errors.Is(mErr, os.ErrNotExist)
		managed := mErr == nil && m.ManagedBy == managedBy
		live, lErr := readOptionalFile(filepath.Join(home, "auth.json"))
		if lErr == nil && !markerCorrupted {
			switch {
			case m != nil:
				// Managed cloud account is live on disk; never copy it into personal stash.
			case live != nil && (isSuspectedManagedAuth(live, managedState, hasPending) || ps.isManagedRefreshToken(live, managedState)):
				// Even if marker was removed externally, never capture a live, pending, or parked Mode B lease RT.
			case live != nil:
				if id, changed := upsertSlotEntry(f, live, now); id != "" {
					activeID = id
					if changed || f.LastActiveSlotID != id {
						f.LastActiveSlotID = id
						dirty = true
					}
				}
			case !managed:
				// Live auth.json is absent while unmanaged (e.g. user ran `codex logout`).
				if f.LastActiveSlotID != "" {
					f.LastActiveSlotID = ""
					dirty = true
				}
			}
		}
	}

	if dirty {
		if err := ps.saveLocked(f); err != nil {
			return PersonalSync{}, err
		}
	}

	return personalList(f, activeID, known), nil
}

func (ps *PersonalStash) list(w *CodexWriter) PersonalSync {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	f, err := ps.loadLocked()
	if err != nil {
		return PersonalSync{}
	}
	active := ""
	if _, err := ReadMarker(w.PrimaryHome()); errors.Is(err, os.ErrNotExist) {
		if live, err := readOptionalFile(filepath.Join(w.PrimaryHome(), "auth.json")); err == nil {
			for _, slot := range f.Slots {
				var a, b bytes.Buffer
				if json.Compact(&a, live) == nil && json.Compact(&b, slot.RawAuth) == nil && bytes.Equal(a.Bytes(), b.Bytes()) {
					active = slot.ID
					break
				}
			}
		}
	}
	return personalList(f, active, nil)
}

func personalList(f *personalStashFile, activeID string, known map[string]bool) PersonalSync {
	res := PersonalSync{Slots: make([]PersonalSlotMeta, 0, len(f.Slots)), ActiveID: activeID}
	for _, s := range f.Slots {
		meta := PersonalSlotMeta{
			ID:               s.ID,
			Email:            s.Email,
			PlanType:         s.PlanType,
			ChatGPTAccountID: s.ChatGPTAccountID,
			ChatGPTUserID:    s.ChatGPTUserID,
			UpdatedAt:        s.UpdatedAt,
			IsActiveOnDisk:   activeID != "" && s.ID == activeID,
		}
		res.Slots = append(res.Slots, meta)
		if known != nil && !known[s.ID] {
			res.Added = append(res.Added, meta)
		}
	}
	return res
}

// SwitchToPersonalSlot atomically switches primary CODEX_HOME to the requested saved personal slot.
// Crash-safe order:
// 1. Validate target slot (copy by value before any slice sort).
// 2. Persist live unmanaged personal login to personal-stash.json FIRST (refusing to overwrite non-ChatGPT auth files).
// 3. Verify compare-before-write consistency on auth.json BEFORE touching config.toml or managed markers.
// 4. Archive any legacy single-slot backup so future cloud takeovers never restore a stale pre-rotation backup.
// 5. Ensure file credential store, clear markers, re-verify unchanged, write target auth.json (0600), and persist active slot.
func (ps *PersonalStash) SwitchToPersonalSlot(w *CodexWriter, slotID string, managedState LocalState, hasPending bool) (PersonalSlotMeta, error) {
	if w == nil || w.PrimaryHome() == "" {
		return PersonalSlotMeta{}, errors.New("未配置 CODEX_HOME 目录")
	}
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return PersonalSlotMeta{}, errors.New("未指定目标本机账号")
	}

	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()

	f, err := ps.loadLocked()
	if err != nil {
		return PersonalSlotMeta{}, err
	}
	ps.seedFromLegacyBackupLocked(f, w)

	var target personalSlotEntry
	found := false
	for i := range f.Slots {
		if f.Slots[i].ID == slotID {
			target = f.Slots[i] // Copy by value so in-place sort in saveLocked cannot alias another slot.
			found = true
			break
		}
	}
	if !found {
		return PersonalSlotMeta{}, errors.New("未找到指定的本机账号")
	}

	home := w.PrimaryHome()
	authPath := filepath.Join(home, "auth.json")
	cfgPath := filepath.Join(home, "config.toml")
	before, err := readOptionalFile(authPath)
	if err != nil {
		return PersonalSlotMeta{}, err
	}
	m, mErr := ReadMarker(home)
	if mErr != nil && !errors.Is(mErr, os.ErrNotExist) {
		return PersonalSlotMeta{}, fmt.Errorf("托管标记损坏，停止切换: %w", mErr)
	}
	managed := mErr == nil && m.ManagedBy == managedBy

	now := time.Now().UTC().Format(time.RFC3339)
	if before != nil && (!managed || !m.ownsAuth(before)) {
		if m != nil || isSuspectedManagedAuth(before, managedState, hasPending) || ps.isManagedRefreshToken(before, managedState) {
			return PersonalSlotMeta{}, errors.New("检测到未归还的独占租约凭据，拒绝覆盖")
		}
		if id, _ := upsertSlotEntry(f, before, now); id == "" {
			return PersonalSlotMeta{}, errNotChatGPTLogin
		}
		// Persist source login to disk BEFORE mutating any live files or markers.
		if err := ps.saveLocked(f); err != nil {
			return PersonalSlotMeta{}, fmt.Errorf("保存当前本机登录失败，已中止切换: %w", err)
		}
	}

	if err := checkUnchanged(authPath, before); err != nil {
		return PersonalSlotMeta{}, err
	}

	// Archive legacy single-slot backup so future cloud takeovers create a fresh backup
	// of the actual live personal login instead of restoring stale pre-rotation credentials.
	if err := archiveStash(w.homeStashDir(home)); err != nil {
		return PersonalSlotMeta{}, fmt.Errorf("归档旧备份失败: %w", err)
	}

	// Ensure Codex reads auth.json rather than shadowed Keychain items.
	if err := w.ensureFileCredentialStore(cfgPath); err != nil {
		return PersonalSlotMeta{}, fmt.Errorf("更新 config.toml 失败: %w", err)
	}

	// Clear managed markers across all homes cleanly.
	for _, h := range w.Homes {
		if h == "" {
			continue
		}
		hm, err := ReadMarker(h)
		if err != nil || hm.ManagedBy != managedBy {
			continue
		}
		if h != home {
			_, _ = w.restoreHome(h, hm)
		} else {
			if err := removeFile(filepath.Join(h, managedMarkerFile)); err != nil {
				return PersonalSlotMeta{}, err
			}
		}
	}

	if err := checkUnchanged(authPath, before); err != nil {
		return PersonalSlotMeta{}, err
	}
	payload := append(bytes.TrimSpace(target.RawAuth), '\n')
	if err := w.replaceUnchanged(authPath, before, payload); err != nil {
		return PersonalSlotMeta{}, err
	}

	f.LastActiveSlotID = target.ID
	if err := ps.saveLocked(f); err != nil {
		return PersonalSlotMeta{}, err
	}
	return PersonalSlotMeta{
		ID:               target.ID,
		Email:            target.Email,
		PlanType:         target.PlanType,
		ChatGPTAccountID: target.ChatGPTAccountID,
		ChatGPTUserID:    target.ChatGPTUserID,
		UpdatedAt:        target.UpdatedAt,
		IsActiveOnDisk:   true,
	}, nil
}

// RemoveSlot deletes a saved personal slot from personal-stash.json and prevents legacy auth.json.bak re-seeding.
func (ps *PersonalStash) RemoveSlot(w *CodexWriter, slotID string, managedState LocalState, hasPending bool) error {
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return errors.New("未指定要移除的本机账号")
	}
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()

	sync, err := ps.syncAndListLocked(w, managedState, hasPending)
	if err != nil {
		return err
	}
	if sync.ActiveID != "" && sync.ActiveID == slotID {
		return errors.New("当前正在使用该本机账号，请先切换后再移除")
	}

	f, err := ps.loadLocked()
	if err != nil {
		return err
	}
	next := make([]personalSlotEntry, 0, len(f.Slots))
	found := false
	for _, s := range f.Slots {
		if s.ID == slotID {
			found = true
			continue
		}
		next = append(next, s)
	}
	if !found {
		return errors.New("未找到指定的本机账号")
	}

	// If legacy auth.json.bak corresponds to this removed slot, record its hash so it won't re-seed.
	if w != nil && w.PrimaryHome() != "" {
		if bakRaw, bErr := readOptionalFile(filepath.Join(w.homeStashDir(w.PrimaryHome()), "auth.json.bak")); bErr == nil && bakRaw != nil {
			if bakSlot, _, _, ok := personalIdentity(bakRaw); ok && bakSlot == slotID {
				h := fileSHA256(bakRaw)
				if !slices.Contains(f.DismissedLegacyHashes, h) {
					f.DismissedLegacyHashes = append(f.DismissedLegacyHashes, h)
				}
			}
		}
	}

	f.Slots = next
	if f.LastActiveSlotID == slotID {
		f.LastActiveSlotID = ""
	}
	return ps.saveLocked(f)
}

// personalDetectedDetail is the concise, token-free log line for an automatically discovered personal login.
func personalDetectedDetail(slot PersonalSlotMeta) string {
	if email := strings.TrimSpace(slot.Email); email != "" {
		return fmt.Sprintf("已自动识别本机账号 (%s)", email)
	}
	return "已自动识别本机账号"
}
