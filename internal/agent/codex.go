package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const managedMarkerFile = ".accts-managed.json"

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

type managedMarker struct {
	ManagedBy  string `json:"managed_by"`
	GrantID    string `json:"grant_id"`
	AccountID  string `json:"account_id"`
	Mode       string `json:"mode"`
	Generation int64  `json:"generation"`
	UpdatedAt  string `json:"updated_at"`
}

// CodexWriter safely writes auth.json & config.toml across CODEX_HOME directories
// while stashing and restoring any pre-existing user credentials.
type CodexWriter struct {
	Homes    []string
	StashDir string
}

func NewCodexWriter(homes []string, stateDir string) *CodexWriter {
	return &CodexWriter{
		Homes:    homes,
		StashDir: filepath.Join(stateDir, "stash"),
	}
}

func (w *CodexWriter) homeStashDir(codexHome string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(codexHome)))
	return filepath.Join(w.StashDir, hex.EncodeToString(sum[:8]))
}

// ApplyManagedAuth backs up personal auth.json/config.toml on first takeover, enforces
// cli_auth_credentials_store = "file" in config.toml, and atomically writes auth.json (0600).
func (w *CodexWriter) ApplyManagedAuth(grantID, accountID, mode string, generation int64, tokens CodexAuthTokens) error {
	if len(w.Homes) == 0 {
		return errors.New("未找到任何 CODEX_HOME 目录")
	}
	if mode == "share" {
		// Defense in depth: Mode A never writes a real refresh_token to disk.
		tokens.RefreshToken = vault.PlaceholderRefreshToken
	}
	payload := CodexAuthFile{
		AuthMode:     "chatgpt",
		OpenAIAPIKey: nil,
		Tokens:       tokens,
		LastRefresh:  time.Now().UTC().Format(time.RFC3339),
	}
	authBytes, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	authBytes = append(authBytes, '\n')

	markerBytes, err := json.MarshalIndent(managedMarker{
		ManagedBy:  "oliver-accts",
		GrantID:    grantID,
		AccountID:  accountID,
		Mode:       mode,
		Generation: generation,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return err
	}

	for _, home := range w.Homes {
		if err := os.MkdirAll(home, 0700); err != nil {
			return fmt.Errorf("创建 %s 失败: %w", home, err)
		}
		markerPath := filepath.Join(home, managedMarkerFile)
		if _, err := os.Stat(markerPath); errors.Is(err, os.ErrNotExist) {
			if err := w.stashOriginals(home); err != nil {
				return fmt.Errorf("备份原有配置失败 (%s): %w", home, err)
			}
		}
		if err := ensureFileCredentialStore(filepath.Join(home, "config.toml")); err != nil {
			return fmt.Errorf("配置 config.toml 失败 (%s): %w", home, err)
		}
		if err := atomicWriteFile(filepath.Join(home, "auth.json"), authBytes, 0600); err != nil {
			return fmt.Errorf("写入 auth.json 失败 (%s): %w", home, err)
		}
		if err := atomicWriteFile(markerPath, markerBytes, 0600); err != nil {
			return fmt.Errorf("写入标记文件失败 (%s): %w", home, err)
		}
	}
	return nil
}

// WipeAndRestore removes managed auth.json files and restores any stashed personal credentials.
// Returns true if at least one stashed auth.json was restored.
func (w *CodexWriter) WipeAndRestore() (restored bool, err error) {
	var firstErr error
	for _, home := range w.Homes {
		markerPath := filepath.Join(home, managedMarkerFile)
		authPath := filepath.Join(home, "auth.json")
		cfgPath := filepath.Join(home, "config.toml")
		stash := w.homeStashDir(home)

		// Remove managed auth.json only if marker exists (or wipe unconditionally when managed).
		if err := os.Remove(authPath); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
		_ = os.Remove(markerPath)

		authBak := filepath.Join(stash, "auth.json.bak")
		if raw, readErr := os.ReadFile(authBak); readErr == nil {
			if writeErr := atomicWriteFile(authPath, raw, 0600); writeErr == nil {
				_ = os.Remove(authBak)
				restored = true
			} else if firstErr == nil {
				firstErr = writeErr
			}
		}

		cfgBak := filepath.Join(stash, "config.toml.bak")
		if raw, readErr := os.ReadFile(cfgBak); readErr == nil {
			if writeErr := atomicWriteFile(cfgPath, raw, 0600); writeErr == nil {
				_ = os.Remove(cfgBak)
			} else if firstErr == nil {
				firstErr = writeErr
			}
		} else if _, noCfg := os.Stat(filepath.Join(stash, "config.toml.absent")); noCfg == nil {
			// config.toml did not exist before takeover; clean up marker.
			_ = os.Remove(filepath.Join(stash, "config.toml.absent"))
		}
	}
	return restored, firstErr
}

// ReadPrimaryAuth reads auth.json from the primary CODEX_HOME.
func (w *CodexWriter) ReadPrimaryAuth() (*CodexAuthFile, string, error) {
	if len(w.Homes) == 0 {
		return nil, "", errors.New("no CODEX_HOME configured")
	}
	raw, err := os.ReadFile(filepath.Join(w.Homes[0], "auth.json"))
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	var doc CodexAuthFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", err
	}
	return &doc, hex.EncodeToString(sum[:]), nil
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

func (w *CodexWriter) stashOriginals(home string) error {
	stash := w.homeStashDir(home)
	if err := os.MkdirAll(stash, 0700); err != nil {
		return err
	}
	authPath := filepath.Join(home, "auth.json")
	if raw, err := os.ReadFile(authPath); err == nil && len(raw) > 0 {
		if err := atomicWriteFile(filepath.Join(stash, "auth.json.bak"), raw, 0600); err != nil {
			return err
		}
	}
	cfgPath := filepath.Join(home, "config.toml")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		if err := atomicWriteFile(filepath.Join(stash, "config.toml.bak"), raw, 0600); err != nil {
			return err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		_ = atomicWriteFile(filepath.Join(stash, "config.toml.absent"), []byte("1"), 0600)
	}
	return nil
}

// ensureFileCredentialStore sets top-level `cli_auth_credentials_store = "file"` in config.toml
// without disturbing any existing TOML sections or user keys.
func ensureFileCredentialStore(cfgPath string) error {
	raw, err := os.ReadFile(cfgPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	const desired = `cli_auth_credentials_store = "file"`
	if len(raw) == 0 {
		return atomicWriteFile(cfgPath, []byte(desired+"\n"), 0600)
	}

	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	inTopLevel := true
	replaced := false
	insertIdx := 0

	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if inTopLevel && strings.HasPrefix(trim, "[") {
			inTopLevel = false
			insertIdx = i
		}
		if inTopLevel {
			if strings.HasPrefix(trim, "cli_auth_credentials_store") {
				eq := strings.IndexByte(trim, '=')
				if eq > 0 && strings.TrimSpace(trim[:eq]) == "cli_auth_credentials_store" {
					lines[i] = desired
					replaced = true
					break
				}
			}
		}
	}

	if !replaced {
		if inTopLevel {
			// Entire file is top-level keys; prepend cleanly.
			lines = append([]string{desired}, lines...)
		} else {
			// Insert just before the first [section] header so it stays top-level.
			updated := make([]string, 0, len(lines)+1)
			updated = append(updated, lines[:insertIdx]...)
			updated = append(updated, desired)
			updated = append(updated, lines[insertIdx:]...)
			lines = updated
		}
	}

	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return atomicWriteFile(cfgPath, []byte(out), 0600)
}

func atomicWriteFile(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".accts-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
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
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
