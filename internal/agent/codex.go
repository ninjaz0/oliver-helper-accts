package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	managedMarkerFile = ".accts-managed.json"
	managedBy         = "oliver-accts"
	phasePreparing    = "preparing"
	phaseManaged      = "managed"
	phaseRestoring    = "restoring"
)

// Serialize the daemon's pushes, fallback repairs and restores, including callers
// that constructed separate writers pointing at the same home.
var codexWriteMu sync.Mutex

// CodexAuthFile matches the exact ~/.codex/auth.json format expected by Codex CLI, IDE extension, and Desktop App.
type CodexAuthFile struct {
	AuthMode     string          `json:"auth_mode"`
	OpenAIAPIKey *string         `json:"OPENAI_API_KEY"`
	Tokens       CodexAuthTokens `json:"tokens"`
	LastRefresh  string          `json:"last_refresh"`
}

type CodexAuthTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

// ManagedMarker records the takeover transaction without persisting any tokens.
type ManagedMarker struct {
	Version              int    `json:"version,omitempty"`
	AccessSHA256         string `json:"access_sha256,omitempty"`
	RefreshSHA256        string `json:"refresh_sha256,omitempty"`
	OriginalAuthSHA      string `json:"original_auth_sha,omitempty"`
	OriginalConfigSHA    string `json:"original_config_sha,omitempty"`
	ManagedBy            string `json:"managed_by"`
	Phase                string `json:"phase"`
	GrantID              string `json:"grant_id"`
	AccountID            string `json:"account_id"`
	ChatGPTAccountID     string `json:"chatgpt_account_id"`
	ChatGPTUserID        string `json:"chatgpt_user_id,omitempty"`
	Mode                 string `json:"mode"`
	Generation           int64  `json:"generation"`
	AuthSHA256           string `json:"auth_sha256"`
	ConfigCreatedByAgent bool   `json:"config_created_by_agent"`
	ConfigManagedSHA256  string `json:"config_managed_sha256"`
	UpdatedAt            string `json:"updated_at"`
}

// CodexWriter safely writes auth.json & config.toml across CODEX_HOME directories
// while stashing and restoring any pre-existing user credentials.
type CodexWriter struct {
	Homes    []string
	StashDir string
	expected map[string]HomeBaseline
}

func NewCodexWriter(homes []string, stateDir string) *CodexWriter {
	return &CodexWriter{
		Homes:    homes,
		StashDir: filepath.Join(stateDir, "stash"),
	}
}

// PrimaryHome is the only authority for a rotating lease.
func (w *CodexWriter) PrimaryHome() string {
	if len(w.Homes) == 0 {
		return ""
	}
	return w.Homes[0]
}

// TargetHomes never distributes a real refresh token to multiple writers.
func (w *CodexWriter) TargetHomes(mode string) []string {
	switch mode {
	case "lease":
		if len(w.Homes) > 0 {
			return w.Homes[:1:1]
		}
	case "share":
		return w.Homes
	}
	return nil
}

func (w *CodexWriter) homeStashDir(codexHome string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(codexHome)))
	return filepath.Join(w.StashDir, hex.EncodeToString(sum[:8]))
}

func fileSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (t CodexAuthTokens) chatGPTAccountID() string {
	if id := strings.TrimSpace(t.AccountID); id != "" {
		return id
	}
	return strings.TrimSpace(oauth.ExtractUserInfo(t.IDToken, t.AccessToken).ChatGPTAccountID)
}

// ReadMarker returns the on-disk marker, including its owner and phase.
// A missing marker returns an error matching os.ErrNotExist.
func ReadMarker(home string) (*ManagedMarker, error) {
	raw, err := readRegularFile(filepath.Join(home, managedMarkerFile))
	if err != nil {
		return nil, err
	}
	var m ManagedMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", managedMarkerFile, err)
	}
	return &m, nil
}

// ReadPrimaryMarker reads the marker associated with ReadPrimaryAuth.
func (w *CodexWriter) ReadPrimaryMarker() (*ManagedMarker, error) {
	if w.PrimaryHome() == "" {
		return nil, errors.New("no CODEX_HOME configured")
	}
	return ReadMarker(w.PrimaryHome())
}

func (m *ManagedMarker) write(home, phase string) error {
	m.Phase = phase
	m.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(home, managedMarkerFile), append(raw, '\n'), 0600)
}

// ApplyManagedAuth persists the originals and a recovery marker before changing
// either live file. The preparing marker already describes the intended bytes.
func (w *CodexWriter) ApplyManagedAuth(grantID, accountID, mode string, generation int64, tokens CodexAuthTokens) error {
	if mode != "share" && mode != "lease" {
		return errors.New("不支持的托管模式")
	}
	homes := w.TargetHomes(mode)
	if len(homes) == 0 {
		return errors.New("未找到任何 CODEX_HOME 目录")
	}
	if mode == "share" {
		tokens.RefreshToken = vault.PlaceholderRefreshToken
	}
	raw, err := json.MarshalIndent(CodexAuthFile{
		AuthMode:    "chatgpt",
		Tokens:      tokens,
		LastRefresh: time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	ui := oauth.ExtractUserInfo(tokens.IDToken, tokens.AccessToken)
	marker := ManagedMarker{
		Version: 1, AccessSHA256: hashToken(tokens.AccessToken), RefreshSHA256: hashToken(tokens.RefreshToken), ManagedBy: managedBy,
		GrantID:          grantID,
		AccountID:        accountID,
		ChatGPTAccountID: tokens.chatGPTAccountID(),
		ChatGPTUserID:    strings.TrimSpace(ui.ChatGPTUserID),
		Mode:             mode,
		Generation:       generation,
		AuthSHA256:       fileSHA256(raw),
	}

	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	for _, home := range homes {
		if err := w.applyHome(home, marker, raw); err != nil {
			return fmt.Errorf("接管 CODEX_HOME 失败 (%s): %w", home, err)
		}
	}
	// When transitioning to a Mode B lease (primary home only), cleanly restore any
	// secondary homes that previously held a demoted Mode A share grant.
	if mode == "lease" && len(w.Homes) > 1 {
		for _, sec := range w.Homes[1:] {
			if sec == "" {
				continue
			}
			prev, err := ReadMarker(sec)
			if err == nil && prev.ManagedBy == managedBy && prev.GrantID != grantID {
				_, _ = w.restoreHome(sec, prev)
			}
		}
	}
	return nil
}

func (w *CodexWriter) applyHome(home string, next ManagedMarker, auth []byte) error {
	if home == "" {
		return errors.New("CODEX_HOME 为空")
	}
	prev, err := ReadMarker(home)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	managed := prev != nil && prev.ManagedBy == managedBy
	if prev != nil && (!managed || prev.Version > 1) {
		return errors.New("未知托管标记")
	}
	if w.expected != nil && managed && prev.Phase != phaseManaged {
		return errors.New(changedLogin)
	}
	if managed && prev.Phase == phaseRestoring {
		// The auth backup may already have been consumed. Finish the old
		// transaction before taking a fresh backup of the restored login.
		if _, err := w.restoreHome(home, prev); err != nil {
			return err
		}
		managed = false
	}

	authPath, cfgPath := filepath.Join(home, "auth.json"), filepath.Join(home, "config.toml")
	current, err := readOptionalFile(authPath)
	if err != nil {
		return err
	}
	cfg, err := readOptionalFile(cfgPath)
	if err != nil {
		return err
	}
	if w.expected != nil {
		if !managed && !w.expected[home].matches(current, cfg) || managed && (prev.Phase != phaseManaged || prev.GrantID != next.GrantID || !prev.ownsAuth(current) || optionalSHA(cfg) != prev.ConfigManagedSHA256) {
			return errors.New(changedLogin)
		}
	}
	out, err := fileCredentialConfig(cfg)
	if err != nil {
		return err
	}
	if !managed {
		next.OriginalAuthSHA, next.OriginalConfigSHA = optionalSHA(current), optionalSHA(cfg)
		if w.expected != nil {
			// A previous outage may have left backups before the preparing
			// marker. They must not replace this takeover's verified originals.
			if err := archiveStash(w.homeStashDir(home)); err != nil {
				return err
			}
		}
		next.ConfigCreatedByAgent, err = w.stashOriginals(home, current, cfg)
		if err != nil {
			return fmt.Errorf("备份原有配置失败: %w", err)
		}
	} else {
		if current != nil && !prev.ownsAuth(current) {
			// Before the first auth rename, the original may still be live.
			// Only that exact original can be replaced on a preparing retry.
			saved, err := readOptionalFile(filepath.Join(w.homeStashDir(home), "auth.json.bak"))
			if err != nil {
				return err
			}
			if prev.Phase != phasePreparing || saved == nil || !bytes.Equal(current, saved) {
				return errors.New("auth.json 已被用户替换，拒绝覆盖")
			}
		}
		next.ConfigCreatedByAgent = prev.ConfigCreatedByAgent
		next.OriginalAuthSHA, next.OriginalConfigSHA = prev.OriginalAuthSHA, prev.OriginalConfigSHA
		next.Version = prev.Version
	}
	next.ConfigManagedSHA256 = fileSHA256(out)
	if next.ConfigCreatedByAgent {
		// A later token push must never turn user additions into disposable
		// agent content, even after a lost marker.
		next.ConfigManagedSHA256 = fileSHA256([]byte(fileStoreSetting + "\n"))
	}
	if err := next.write(home, phasePreparing); err != nil {
		return err
	}
	if !bytes.Equal(cfg, out) {
		if err := checkUnchanged(cfgPath, cfg); err != nil {
			return err
		}
		if err := atomicWriteFile(cfgPath, out, 0600); err != nil {
			return err
		}
	}
	if err := checkUnchanged(authPath, current); err != nil {
		return err
	}
	if err := atomicWriteFile(authPath, auth, 0600); err != nil {
		return err
	}
	return next.write(home, phaseManaged)
}

func (w *CodexWriter) stashOriginals(home string, auth, cfg []byte) (bool, error) {
	stash := w.homeStashDir(home)
	var doc CodexAuthFile
	if auth != nil && (json.Unmarshal(auth, &doc) != nil || doc.Tokens.RefreshToken != vault.PlaceholderRefreshToken) {
		if err := stashOnce(filepath.Join(stash, "auth.json.bak"), auth); err != nil {
			return false, err
		}
	}
	// Keep the original absence across an interrupted or marker-less reapply.
	absent := filepath.Join(stash, "config.toml.absent")
	if _, err := readRegularFile(absent); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if cfg == nil {
		return true, stashOnce(absent, []byte("1"))
	}
	return false, stashOnce(filepath.Join(stash, "config.toml.bak"), cfg)
}

func stashOnce(path string, data []byte) error {
	if _, err := readRegularFile(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicCreateFile(path, data)
}

// WipeAndRestore restores all grants for an explicit local restore or revocation.
func (w *CodexWriter) WipeAndRestore() (restored bool, err error) {
	return w.WipeAndRestoreForGrant("")
}

// WipeAndRestoreForGrant skips foreign and stale grants. restored reports
// whether at least one original auth.json was reinstated.
func (w *CodexWriter) WipeAndRestoreForGrant(expectedGrantID string) (restored bool, err error) {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	for _, home := range w.Homes {
		if home == "" {
			continue
		}
		m, readErr := ReadMarker(home)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr == nil {
			if m.ManagedBy != managedBy || (expectedGrantID != "" && m.GrantID != expectedGrantID) {
				continue
			}
			var ok bool
			ok, readErr = w.restoreHome(home, m)
			restored = restored || ok
		}
		if readErr != nil {
			err = errors.Join(err, fmt.Errorf("恢复 CODEX_HOME 失败 (%s): %w", home, readErr))
		}
	}
	return restored, err
}

func optionalSHA(b []byte) string {
	if b == nil {
		return ""
	}
	return fileSHA256(b)
}

func (m *ManagedMarker) ownsAuth(raw []byte) bool {
	if m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || !json.Valid(raw) || m.GrantID == "" || m.AccountID == "" || m.Mode != "lease" && m.Mode != "share" {
		return false
	}
	if fileSHA256(raw) == m.AuthSHA256 {
		return true
	}
	if m.Phase != phaseManaged || m.Mode != "lease" || m.Generation < 1 {
		return false
	}
	var doc CodexAuthFile
	return json.Unmarshal(raw, &doc) == nil && m.matchesLease(raw) && (hashToken(doc.Tokens.RefreshToken) == m.RefreshSHA256 || doc.Tokens.AccessToken != "" && hashToken(doc.Tokens.AccessToken) == m.AccessSHA256)
}

func (m *ManagedMarker) matchesLease(raw []byte) bool {
	_, ui, account, ok := personalIdentity(raw)
	return ok && m.ChatGPTUserID != "" && m.ChatGPTUserID == ui.ChatGPTUserID && m.ChatGPTAccountID != "" && m.ChatGPTAccountID == account
}

// A queued rotation can be newer than the marker. Its private fingerprint
// binds the new bytes to the same grant, identity and generation.
func isProvenOwnedByGrant(m *ManagedMarker, raw []byte, st LocalState) bool {
	if m == nil || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || st.GrantID == "" || st.GrantID != m.GrantID || st.AccountID != m.AccountID || st.Mode != m.Mode {
		return false
	}
	if m.Mode == "share" {
		return m.ownsAuth(raw)
	}
	var doc CodexAuthFile
	if m.Mode != "lease" || json.Unmarshal(raw, &doc) != nil || doc.Tokens.RefreshToken == "" || !m.matchesLease(raw) || st.Generation < m.Generation || m.Generation < 1 {
		return false
	}
	if st.ChatGPTUserID != "" && st.ChatGPTUserID != m.ChatGPTUserID || st.ChatGPTAccountID != "" && st.ChatGPTAccountID != m.ChatGPTAccountID {
		return false
	}
	if m.Phase == phaseManaged && st.Generation == m.Generation && m.RefreshSHA256 == st.LastRTHash && st.LastRTHash != "" && m.ownsAuth(raw) {
		return true
	}
	return hashToken(doc.Tokens.RefreshToken) == st.LastRTHash && (m.ownsAuth(raw) || m.Phase == phaseManaged && st.Generation > m.Generation)
}

func (w *CodexWriter) restoreHome(home string, m *ManagedMarker) (bool, error) {
	stash := w.homeStashDir(home)
	authPath, backup := filepath.Join(home, "auth.json"), filepath.Join(stash, "auth.json.bak")
	saved, err := readOptionalFile(backup)
	if err != nil {
		return false, err
	}
	live, err := readOptionalFile(authPath)
	if err != nil {
		return false, err
	}
	alreadyRestored := saved != nil && live != nil && bytes.Equal(live, saved)
	owned := live != nil && m.ownsAuth(live)
	// After consuming a backup we expect a non-managed login on retry and
	// must still finish restoring the config. Otherwise a different login
	// means the user has taken back control of both files.
	replaced := live != nil && !owned && !alreadyRestored && (m.Phase != phaseRestoring || saved != nil)
	if owned && !alreadyRestored {
		// Pin rotated lease bytes for a retry after the restoring marker.
		m.AuthSHA256 = fileSHA256(live)
	} else {
		m.AuthSHA256 = ""
	}
	if err := m.write(home, phaseRestoring); err != nil {
		return false, err
	}
	if err := checkUnchanged(authPath, live); err != nil {
		return false, err
	}
	restored := false
	switch {
	case replaced:
		if err := archiveStash(stash); err != nil {
			return false, err
		}
		return false, removeFile(filepath.Join(home, managedMarkerFile))
	case saved != nil:
		if !alreadyRestored {
			if err := atomicWriteFile(authPath, saved, 0600); err != nil {
				return false, err
			}
		}
		restored = true
		if err := removeFile(backup); err != nil {
			return restored, err
		}
	case owned:
		if err := removeFile(authPath); err != nil {
			return false, err
		}
	}
	if err := restoreConfig(home, stash, m); err != nil {
		return restored, err
	}
	return restored, removeFile(filepath.Join(home, managedMarkerFile))
}

// Keep old originals available for manual recovery, outside the active slots.
// Move the whole stash together so no later grant can restore half of it.
func archiveStash(stash string) error {
	if _, err := os.Lstat(stash); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	parent := filepath.Dir(stash)
	dir, err := os.MkdirTemp(parent, filepath.Base(stash)+"-previous-*")
	if err != nil {
		return err
	}
	if err := replaceFile(stash, filepath.Join(dir, "originals")); err != nil {
		return err
	}
	return errors.Join(syncDir(dir), syncDir(parent))
}

func restoreConfig(home, stash string, m *ManagedMarker) error {
	path, backup := filepath.Join(home, "config.toml"), filepath.Join(stash, "config.toml.bak")
	saved, err := readOptionalFile(backup)
	if err != nil {
		return err
	}
	if saved != nil {
		current, err := readOptionalFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, saved) && optionalSHA(current) != m.ConfigManagedSHA256 {
			return errors.New("config.toml 已被修改，保留当前配置")
		}
		if err := checkUnchanged(path, current); err != nil {
			return err
		}
		if err := atomicWriteFile(path, saved, 0600); err != nil {
			return err
		}
		if err := removeFile(backup); err != nil {
			return err
		}
	} else if m.ConfigCreatedByAgent {
		current, err := readOptionalFile(path)
		if err != nil {
			return err
		}
		if current != nil && fileSHA256(current) == m.ConfigManagedSHA256 {
			if err := checkUnchanged(path, current); err != nil {
				return err
			}
			if err := removeFile(path); err != nil {
				return err
			}
		}
	}
	return removeFile(filepath.Join(stash, "config.toml.absent"))
}

// ReadPrimaryAuth reads auth.json from the primary CODEX_HOME.
func (w *CodexWriter) ReadPrimaryAuth() (*CodexAuthFile, string, error) {
	if w.PrimaryHome() == "" {
		return nil, "", errors.New("no CODEX_HOME configured")
	}
	raw, err := readRegularFile(filepath.Join(w.PrimaryHome(), "auth.json"))
	if err != nil {
		return nil, "", err
	}
	var doc CodexAuthFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", err
	}
	return &doc, fileSHA256(raw), nil
}

// A logout may remove the marker and install a personal login between
// the two file reads. Reject that snapshot before advancing any local state.
func (w *CodexWriter) readAuthForMarker(before ManagedMarker) (*CodexAuthFile, error) {
	doc, _, err := w.ReadPrimaryAuth()
	if err != nil {
		return nil, fmt.Errorf("读取托管 auth.json 失败: %w", err)
	}
	after, err := w.ReadPrimaryMarker()
	if err != nil || *after != before {
		return nil, errors.New(changedLogin)
	}
	return doc, nil
}

// HasStash reports whether any CODEX_HOME has a saved personal login backup.
func (w *CodexWriter) HasStash() bool {
	for _, home := range w.Homes {
		if _, err := os.Stat(filepath.Join(w.homeStashDir(home), "auth.json.bak")); err == nil {
			return true
		}
	}
	return false
}

const fileStoreSetting = "cli_auth_credentials_store = \"file\""

// ensureFileCredentialStore edits just the root credential store setting.
func ensureFileCredentialStore(cfgPath string) error {
	raw, err := readOptionalFile(cfgPath)
	if err != nil {
		return err
	}
	out, err := fileCredentialConfig(raw)
	if err != nil || bytes.Equal(raw, out) {
		return err
	}
	return atomicWriteFile(cfgPath, out, 0600)
}

// Work on byte ranges so comments, quoted keys, the BOM and line endings
// survive the edit. A table header can start only at a statement boundary.
func fileCredentialConfig(raw []byte) ([]byte, error) {
	s := string(raw)
	newline := "\n"
	if strings.Contains(s, "\r\n") {
		newline = "\r\n"
	}
	insert := 0
	if strings.HasPrefix(s, "\uFEFF") {
		insert = len("\uFEFF")
	}
	for pos := insert; pos < len(s); {
		line := pos
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
			pos++
		}
		if pos < len(s) && s[pos] == '[' {
			insert = line
			break
		}
		end, err := tomlStatementEnd(s, pos)
		if err != nil {
			return nil, err
		}
		if key, value, ok := strings.Cut(s[pos:end], "="); ok {
			switch strings.TrimSpace(key) {
			case "cli_auth_credentials_store", "\"cli_auth_credentials_store\"", "'cli_auth_credentials_store'":
				start := end - len(strings.TrimLeft(value, " \t"))
				stop := end - len(value) + len(strings.TrimRight(value, " \t"))
				if start >= stop {
					return nil, errors.New("config.toml 中的 cli_auth_credentials_store 缺少值")
				}
				return []byte(s[:start] + "\"file\"" + s[stop:]), nil
			}
		}
		// Skip the trailing comment and newline.
		n := strings.IndexByte(s[end:], '\n')
		if n < 0 {
			break
		}
		pos = end + n + 1
	}
	return []byte(s[:insert] + fileStoreSetting + newline + s[insert:]), nil
}

func tomlStatementEnd(s string, pos int) (int, error) {
	depth := 0
	for pos < len(s) {
		switch s[pos] {
		case '#', '\r', '\n':
			if depth == 0 {
				return pos, nil
			}
			if s[pos] == '#' {
				n := strings.IndexByte(s[pos:], '\n')
				if n < 0 {
					return 0, errors.New("config.toml 数组或内联表未闭合")
				}
				pos += n
			}
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case '"', '\'':
			next, err := tomlStringEnd(s, pos)
			if err != nil {
				return 0, err
			}
			pos = next
			continue
		}
		pos++
	}
	if depth != 0 {
		return 0, errors.New("config.toml 数组或内联表未闭合")
	}
	return pos, nil
}

func tomlStringEnd(s string, pos int) (int, error) {
	quote := s[pos]
	multi := pos+2 < len(s) && s[pos+1] == quote && s[pos+2] == quote
	pos++
	if multi {
		pos += 2
	}
	for pos < len(s) {
		switch {
		case quote == '"' && s[pos] == '\\':
			pos += 2
		case s[pos] == quote:
			if !multi {
				return pos + 1, nil
			}
			// One or two quotes may immediately precede the closing triple.
			start := pos
			for pos < len(s) && s[pos] == quote {
				pos++
			}
			if pos-start >= 3 {
				return pos, nil
			}
		case !multi && (s[pos] == '\r' || s[pos] == '\n'):
			return 0, errors.New("config.toml 单行字符串未闭合")
		default:
			pos++
		}
	}
	return 0, errors.New("config.toml 字符串未闭合")
}

func readRegularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	return os.ReadFile(path)
}

// A nil slice denotes absence. An existing empty file must also be backed up.
func readOptionalFile(path string) ([]byte, error) {
	raw, err := readRegularFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

// Recheck after syncing the backups and marker: Codex itself does not
// participate in codexWriteMu and may have logged in during those writes.
func checkUnchanged(path string, before []byte) error {
	current, err := readOptionalFile(path)
	if err != nil {
		return err
	}
	if (before == nil) != (current == nil) || !bytes.Equal(before, current) {
		return fmt.Errorf("%s 已被其他程序修改，停止覆盖", path)
	}
	return nil
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	err = f.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) {
		return nil
	}
	return err
}

func atomicWriteFile(dst string, data []byte, perm os.FileMode) error {
	return publishFile(dst, data, perm, replaceFile)
}

// Link only a completed, synced file. O_EXCL followed by Write can leave a
// partial backup that a later takeover would mistake for the original.
func atomicCreateFile(dst string, data []byte) error {
	return publishFile(dst, data, 0600, func(src, dst string) error {
		if err := os.Link(src, dst); err != nil {
			return err
		}
		return os.Remove(src)
	})
}

// A new stash directory must itself survive a crash before the first takeover.
func ensurePrivateDir(dir string) error {
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return os.ErrNotExist
	}
	// Existing ancestors can be shared (e.g. the user's home directory).
	if err := ensurePrivateDir(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := hardenPrivatePath(dir, true); err != nil {
		return err
	}
	return syncDir(parent)
}

func publishFile(dst string, data []byte, perm os.FileMode, publish func(string, string) error) error {
	dir := filepath.Dir(dst)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".accts-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	private := perm&0077 == 0
	if private {
		err = hardenPrivatePath(tmp.Name(), false)
	} else {
		err = tmp.Chmod(perm)
	}
	if err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := publish(tmp.Name(), dst); err != nil {
		return err
	}
	if private && runtime.GOOS == "windows" {
		if err := hardenPrivatePath(dst, false); err != nil {
			return err
		}
	}
	return syncDir(dir)
}
