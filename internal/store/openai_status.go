package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Older servers ignore this singleton. No change to existing rows or user_version.
const statusSchema = `
CREATE TABLE IF NOT EXISTS openai_status_settings (
 id INTEGER PRIMARY KEY CHECK (id=1),
 revision INTEGER NOT NULL,
 settings TEXT NOT NULL
);`

type StatusSettings struct {
	Revision int64           `json:"-"`
	Audience string          `json:"audience"`
	Manual   *ManualIncident `json:"manual,omitempty"`
	Hidden   []string        `json:"hidden,omitempty"`
}

type ManualIncident struct {
	ID      string    `json:"id"`
	Scope   string    `json:"scope"`
	Level   string    `json:"level"`
	Text    string    `json:"text"`
	Updated time.Time `json:"updatedAt"`
	Expires time.Time `json:"expiresAt"`
}

func (s *Store) StatusSettings() (StatusSettings, error) {
	var cfg StatusSettings
	var raw string
	err := s.db.QueryRow("SELECT revision,settings FROM openai_status_settings WHERE id=1").Scan(&cfg.Revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return StatusSettings{Audience: "off"}, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &cfg)
	}
	return cfg, err
}

// SaveStatusSettings requires the version the operator actually saw. Only
// settings survive a restart, never the last successful upstream response.
func (s *Store) SaveStatusSettings(next StatusSettings, actor, detail string) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var res sql.Result
	if next.Revision == 1 {
		res, err = tx.Exec("INSERT INTO openai_status_settings VALUES(1,1,?) ON CONFLICT(id) DO NOTHING", string(raw))
	} else {
		res, err = tx.Exec("UPDATE openai_status_settings SET settings=?,revision=? WHERE id=1 AND revision=?", string(raw), next.Revision, next.Revision-1)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: 提醒设置已变化，请刷新后重试", ErrConflict)
	}
	if err := s.recordAuditTx(tx, "", actor, "openai_status.change", "settings", "openai_status", detail, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}
