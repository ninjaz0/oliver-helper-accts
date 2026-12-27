package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestOpenAIStatusSettingsUpgrade(t *testing.T) {
	v, _ := vault.New(make([]byte, 32))
	file := filepath.Join(t.TempDir(), "test.db")
	open := func() *Store {
		s, err := Open(file, v)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	// Recreate the previous layout.
	if _, err := s.db.Exec("DROP TABLE openai_status_settings"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	cfg, err := s.StatusSettings()
	if err != nil || cfg.Revision != 0 || cfg.Audience != "off" {
		t.Fatal(cfg, err)
	}
	cfg.Revision = 1
	cfg.Audience = "insiders"
	cfg.Hidden = []string{"event123"}
	cfg.Manual = &ManualIncident{ID: "manual", Text: "登录变慢", Expires: time.Now().UTC()}
	if err := s.SaveStatusSettings(cfg, "admin", "修改提醒"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveStatusSettings(cfg, "admin", "重复操作"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	got, err := s.StatusSettings()
	if err != nil || got.Revision != 1 || got.Audience != "insiders" || got.Manual == nil || *got.Manual != *cfg.Manual || len(got.Hidden) != 1 || got.Hidden[0] != "event123" {
		t.Fatal(got, err)
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM audit_logs WHERE action='openai_status.change'").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
}
