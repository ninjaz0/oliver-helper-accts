package store

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var ErrReportLimit = errors.New("上报过于频繁，请稍后再试")

type ClientReport struct {
	Version     int64           `json:"version"`
	ID          string          `json:"id"`
	TenantID    string          `json:"tenantId"`
	DeviceID    string          `json:"deviceId"`
	Verified    bool            `json:"verified"`
	Kind        string          `json:"kind"`
	Category    string          `json:"category"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Contact     string          `json:"contact"`
	AppVersion  string          `json:"appVersion"`
	OS          string          `json:"os"`
	Arch        string          `json:"arch"`
	Fingerprint string          `json:"fingerprint"`
	Count       int             `json:"count"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	PayloadSize int             `json:"payloadSize"`
	Status      string          `json:"status"`
	AdminNote   string          `json:"adminNote"`
	ClientIP    string          `json:"clientIp"`
	CreatedAt   int64           `json:"createdAt"`
	UpdatedAt   int64           `json:"updatedAt"`
}

type ServerError struct {
	Fingerprint string `json:"fingerprint"`
	Level       string `json:"level"`
	Component   string `json:"component"`
	Message     string `json:"message"`
	Stack       string `json:"stack,omitempty"`
	Context     string `json:"context,omitempty"`
	Count       int    `json:"count"`
	FirstSeen   int64  `json:"firstSeen"`
	LastSeen    int64  `json:"lastSeen"`
	ResolvedAt  int64  `json:"resolvedAt"`
	Reopened    bool   `json:"reopened"`
}

func (s *Store) CreateReport(key string, r ClientReport) (string, bool, error) {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err := z.Write(r.Payload); err != nil {
		return "", false, err
	}
	if err := z.Close(); err != nil {
		return "", false, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	hash := HashSHA256(r.DeviceID + "|" + key)
	var id string
	err = tx.QueryRow("SELECT id FROM client_reports WHERE request_hash=?", hash).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if err != sql.ErrNoRows {
		return "", false, err
	}
	now := s.Now().Unix()
	var day, hour, ip int
	err = tx.QueryRow(`SELECT count(*),count(*) FILTER(WHERE at>?),count(*) FILTER(WHERE at>? AND client_ip=?) FROM report_limits WHERE device_id=? AND at>?`, now-3600, now-3600, r.ClientIP, r.DeviceID, now-86400).Scan(&day, &hour, &ip)
	if err != nil {
		return "", false, err
	}
	actor := "anonymous"
	if r.DeviceID != "" {
		if day >= 100 || hour >= 20 {
			return "", false, ErrReportLimit
		}
		actor = "device:" + r.DeviceID
	} else if hour >= 60 || ip >= 5 {
		return "", false, ErrReportLimit
	}
	if _, err = tx.Exec("INSERT INTO report_limits(device_id,client_ip,at) VALUES(?,?,?)", r.DeviceID, r.ClientIP, now); err != nil {
		return "", false, err
	}
	const alphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	var b [8]byte
	rand.Read(b[:])
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	id = "R-" + string(b[:])
	_, err = tx.Exec(`INSERT INTO client_reports(id,request_hash,tenant_id,device_id,verified,kind,category,title,description,contact,app_version,os,arch,fingerprint,payload,payload_size,client_ip,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, hash, r.TenantID, r.DeviceID, r.DeviceID != "", r.Kind, r.Category, r.Title, r.Description, r.Contact, r.AppVersion, r.OS, r.Arch, r.Fingerprint, buf.Bytes(), len(r.Payload), r.ClientIP, now, now)
	if err != nil {
		return "", false, err
	}
	// Bound anonymous disk consumption even between maintenance passes.
	if r.DeviceID == "" {
		if _, err = tx.Exec(`DELETE FROM client_reports WHERE rowid IN
			(SELECT rowid FROM client_reports WHERE device_id='' ORDER BY created_at DESC,rowid DESC LIMIT -1 OFFSET 500)`); err != nil {
			return "", false, err
		}
	}
	if err = s.recordAuditTx(tx, r.TenantID, actor, "client_report.create", "client_report", id, "", now); err != nil {
		return "", false, err
	}
	return id, false, tx.Commit()
}

type ReportFilter struct {
	ID, Status, Kind, Tenant, Device, Query, BeforeID, Component string
	Before                                                       int64
	Limit                                                        int
}

func (s *Store) Reports(f ReportFilter) ([]ClientReport, error) {
	return reportsQuery(s.db, f, 0)
}

const reportsFrom = ` FROM client_reports a WHERE (?1='' OR id=?1) AND (?2='' OR status=?2) AND (?3='' OR kind=?3) AND (?4='' OR tenant_id=?4) AND (?5='' OR device_id=?5)
 AND (?6=0 OR (created_at,id)<(?6,?7)) AND instr(lower(id||' '||title||' '||description||' '||contact||' '||device_id||' '||tenant_id),lower(?8))>0`

func (f ReportFilter) args() []any {
	return []any{f.ID, f.Status, f.Kind, f.Tenant, f.Device, f.Before, f.BeforeID, f.Query}
}

// ReportsPage counts and reads the same snapshot, even past the last page.
func (s *Store) ReportsPage(f ReportFilter, offset int) ([]ClientReport, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var total int
	if err := tx.QueryRow("SELECT count(*)"+reportsFrom, f.args()...).Scan(&total); err != nil {
		return nil, 0, err
	}
	out, err := reportsQuery(tx, f, offset)
	return out, total, err
}

func reportsQuery(q BudgetQuery, f ReportFilter, offset int) ([]ClientReport, error) {
	blob := "NULL"
	if f.ID != "" {
		blob = "payload"
	}
	rows, err := q.Query(`SELECT version,id,tenant_id,device_id,verified,kind,category,title,description,contact,app_version,os,arch,fingerprint,
 (SELECT count(*) FROM client_reports b WHERE b.fingerprint=a.fingerprint AND (?4='' OR b.tenant_id=?4)),payload_size,status,admin_note,client_ip,created_at,updated_at,`+blob+reportsFrom+
		" ORDER BY created_at DESC,id DESC LIMIT ?9 OFFSET ?10", append(f.args(), pageSize(f.Limit), max(0, offset))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClientReport{}
	for rows.Next() {
		var r ClientReport
		var raw []byte
		if err = rows.Scan(&r.Version, &r.ID, &r.TenantID, &r.DeviceID, &r.Verified, &r.Kind, &r.Category, &r.Title, &r.Description, &r.Contact, &r.AppVersion, &r.OS, &r.Arch, &r.Fingerprint, &r.Count, &r.PayloadSize, &r.Status, &r.AdminNote, &r.ClientIP, &r.CreatedAt, &r.UpdatedAt, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			z, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				return nil, err
			}
			r.Payload, err = io.ReadAll(io.LimitReader(z, (2<<20)+1))
			z.Close()
			if err != nil || len(r.Payload) != r.PayloadSize || !json.Valid(r.Payload) {
				return nil, errors.New("上报内容损坏")
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) UpsertServerErrors(batch []ServerError) error {
	if len(batch) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range batch {
		_, err = tx.Exec(`INSERT INTO server_errors(fingerprint,level,component,message,stack,context,count,first_seen,last_seen) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(fingerprint) DO UPDATE SET message=excluded.message,stack=excluded.stack,context=excluded.context,
 count=count+excluded.count,last_seen=excluded.last_seen,reopened=(resolved_at>0 OR reopened),resolved_at=0`, e.Fingerprint, e.Level, e.Component, e.Message, e.Stack, e.Context, max(1, e.Count), e.FirstSeen, e.LastSeen)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ServerErrors(f ReportFilter) ([]ServerError, error) {
	rows, err := s.db.Query(`SELECT fingerprint,level,component,message,count,first_seen,last_seen,resolved_at,reopened,CASE WHEN ?<>'' THEN stack ELSE '' END,CASE WHEN ?<>'' THEN context ELSE '' END
 FROM server_errors WHERE (?='' OR fingerprint=?) AND (?='' OR component=?) AND (? NOT IN ('open','resolved') OR (resolved_at=0)=(?='open'))
 AND instr(lower(message||' '||component),lower(?))>0 ORDER BY last_seen DESC LIMIT 2000`, f.ID, f.ID, f.ID, f.ID, f.Component, f.Component, f.Status, f.Status, f.Query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServerError{}
	for rows.Next() {
		var e ServerError
		if err = rows.Scan(&e.Fingerprint, &e.Level, &e.Component, &e.Message, &e.Count, &e.FirstSeen, &e.LastSeen, &e.ResolvedAt, &e.Reopened, &e.Stack, &e.Context); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ErrorSummary() (int, int, error) {
	var a, b int
	err := s.db.QueryRow("SELECT (SELECT count(*) FROM client_reports WHERE status='new'),(SELECT count(*) FROM server_errors WHERE resolved_at=0)").Scan(&a, &b)
	return a, b, err
}

func (s *Store) ChangeError(actor, action, id string) error {
	if action != "server_error.resolve" && action != "server_error.delete" {
		return ErrInvalid
	}
	return s.changeError(actor, action, id, nil, nil, nil)
}

// ChangeReportVersioned rejects stale edits and deletes, including two
// different updates in the same Unix second.
func (s *Store) ChangeReportVersioned(actor, action, id string, status, note *string, version int64) error {
	if action != "client_report.update" && action != "client_report.delete" {
		return ErrInvalid
	}
	return s.changeError(actor, action, id, status, note, &version)
}

func (s *Store) changeError(actor, action, id string, status, note *string, version *int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var res sql.Result
	switch action {
	case "client_report.update":
		res, err = tx.Exec("UPDATE client_reports SET status=coalesce(?,status),admin_note=coalesce(?,admin_note),updated_at=?,version=version+1 WHERE id=? AND version=?", status, note, now, id, version)
	case "client_report.delete":
		res, err = tx.Exec("DELETE FROM client_reports WHERE id=? AND version=?", id, version)
	case "server_error.resolve":
		res, err = tx.Exec("UPDATE server_errors SET resolved_at=?,reopened=0 WHERE fingerprint=?", now, id)
	case "server_error.delete":
		res, err = tx.Exec("DELETE FROM server_errors WHERE fingerprint=?", id)
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if version != nil {
			return conflict("report_version", "问题报告已更新或删除")
		}
		return ErrNotFound
	}
	target, _, _ := strings.Cut(action, ".")
	if err = s.recordAuditTx(tx, "", actor, action, target, id, "", now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) PruneErrors() error {
	now := s.Now().Unix()
	for _, q := range []string{
		"DELETE FROM report_limits WHERE at<=?-86400",
		"DELETE FROM client_reports WHERE created_at<?-90*86400",
		"DELETE FROM server_errors WHERE last_seen<?-30*86400",
	} {
		if _, err := s.db.Exec(q, now); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(`DELETE FROM client_reports WHERE id IN (SELECT id FROM client_reports ORDER BY (status IN ('resolved','ignored')),created_at DESC,rowid DESC LIMIT -1 OFFSET 5000);
 DELETE FROM server_errors WHERE fingerprint IN (SELECT fingerprint FROM server_errors ORDER BY last_seen DESC LIMIT -1 OFFSET 2000)`)
	return err
}
