package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

const storeKey = "cli_auth_credentials_store"

// Keep byte offsets so an edit never reserializes unrelated preferences,
// comments, the BOM or line endings. When absent, line is the insertion point.
type storeSetting struct {
	line, start, end int
	value            string
}

func (s storeSetting) present() bool { return s.end > s.start }

func credentialStore(raw []byte) (storeSetting, error) {
	invalid := errors.New("无法确认 config.toml 中的凭据存储设置")
	doc := bytes.TrimPrefix(raw, []byte("\uFEFF"))
	var root map[string]any
	if toml.Unmarshal(doc, &root) != nil { // also reject duplicate or ambiguous keys
		return storeSetting{}, invalid
	}
	offset := len(raw) - len(doc)
	setting := storeSetting{line: offset}
	var p unstable.Parser
	p.Reset(doc)
	for p.NextExpression() {
		n := p.Expression()
		key := n.Key()
		if !key.Next() {
			return storeSetting{}, invalid
		}
		line := offset + bytes.LastIndexByte(doc[:key.Node().Raw.Offset], '\n') + 1
		if n.Kind == unstable.Table || n.Kind == unstable.ArrayTable {
			setting.line = line
			break
		}
		if string(key.Node().Data) != storeKey || !key.IsLast() {
			continue
		}
		v := n.Value()
		if v.Kind != unstable.String {
			return storeSetting{}, invalid
		}
		start := offset + int(v.Raw.Offset)
		return storeSetting{line, start, start + int(v.Raw.Length), string(v.Data)}, nil
	}
	if _, exists := root[storeKey]; exists || p.Error() != nil {
		return storeSetting{}, invalid
	}
	return setting, nil
}

func fileCredentialConfig(raw []byte) ([]byte, error) {
	key, err := credentialStore(raw)
	if err != nil {
		return nil, err
	}
	s := string(raw)
	if key.present() {
		if key.value == "file" {
			return raw, nil
		}
		return []byte(s[:key.start] + `"file"` + s[key.end:]), nil
	}
	newline := "\n"
	if strings.Contains(s, "\r\n") {
		newline = "\r\n"
	}
	return []byte(s[:key.line] + fileStoreSetting + newline + s[key.line:]), nil
}

// ConfigManagedSHA256 identifies the exact bytes installed at takeover. A
// later desktop preference edit is safe to keep, never safe to discard.
func (m *ManagedMarker) acceptsConfig(cfg []byte) bool {
	if m.ConfigManagedSHA256 == "" || cfg == nil {
		return false
	}
	if fileSHA256(cfg) == m.ConfigManagedSHA256 {
		return true
	}
	if m.Version != 1 || m.ConfigCreatedByAgent != (m.OriginalConfigSHA == "") {
		return false
	}
	if hash, err := hex.DecodeString(m.ConfigManagedSHA256); err != nil || len(hash) != sha256.Size {
		return false
	}
	key, err := credentialStore(cfg)
	return err == nil && key.value == "file"
}

// Undo just our root setting when ChatGPT changed the rest of the file.
// A trailing comment on an inserted setting becomes a standalone comment.
func restoreStoreSetting(current, saved []byte) ([]byte, error) {
	live, err := credentialStore(current)
	if err != nil || live.value != "file" {
		return nil, errors.New(changedLogin)
	}
	original, err := credentialStore(saved)
	if err != nil {
		return nil, err
	}
	s := string(current)
	if original.present() {
		if original.value == "file" {
			return current, nil
		}
		return []byte(s[:live.start] + string(saved[original.start:original.end]) + s[live.end:]), nil
	}
	rest := strings.TrimLeft(s[live.end:], " \t")
	rest = strings.TrimPrefix(strings.TrimPrefix(rest, "\r"), "\n")
	return []byte(s[:live.line] + rest), nil
}

func sameStoreSetting(a, b []byte) bool {
	x, e1 := credentialStore(a)
	y, e2 := credentialStore(b)
	return e1 == nil && e2 == nil && x.present() == y.present() && x.value == y.value
}

// The lifecycle journal pins the expected result before auth is restored.
// Compare the original bytes again at commit, even for a no-op.
type configRestore struct{ before, after []byte }

func (r configRestore) apply(w *CodexWriter, home, stash string) error {
	path := filepath.Join(home, "config.toml")
	if err := checkUnchanged(path, r.before); err != nil {
		return err
	}
	if r.after == nil && r.before != nil {
		if err := w.changeFrom(path, r.before, nil, false); err != nil {
			return err
		}
	} else if r.after != nil && (r.before == nil || !bytes.Equal(r.before, r.after)) {
		if err := w.changeFrom(path, r.before, r.after, false); err != nil {
			return err
		}
	}
	if err := w.change(filepath.Join(stash, "config.toml.bak"), nil, false); err != nil {
		return err
	}
	return w.change(filepath.Join(stash, "config.toml.absent"), nil, false)
}
