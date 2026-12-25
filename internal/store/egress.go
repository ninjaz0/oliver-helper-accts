package store

import "context"

// Exit address records live in egress.db. These lookups decide who may report
// and whose address may be shown. They only read, never touch presence, and
// their context bounds how long they wait for the shared connection.

// EgressDevice is a device as the exit address views need it.
type EgressDevice struct {
	ID, TenantID, Name, OS string
	// Active means the device is signed in and its user is not suspended.
	Active bool
}

const egressDeviceQuery = `SELECT d.id, d.tenant_id, d.name, d.os, d.status = 'active' AND t.status = 'active'
	FROM devices d JOIN tenants t ON t.id = d.tenant_id `

func (s *Store) egressDevices(ctx context.Context, where string, args ...any) ([]EgressDevice, error) {
	rows, err := s.db.QueryContext(ctx, egressDeviceQuery+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EgressDevice
	for rows.Next() {
		var d EgressDevice
		if err := rows.Scan(&d.ID, &d.TenantID, &d.Name, &d.OS, &d.Active); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// EgressDevices looks up devices by id. Unknown ids are missing in the result.
func (s *Store) EgressDevices(ctx context.Context, deviceIDs []string) ([]EgressDevice, error) {
	var out []EgressDevice
	err := forEachChunk(uniqueNonEmpty(deviceIDs), func(chunk []string) error {
		found, err := s.egressDevices(ctx, `WHERE d.id IN (`+placeholders(len(chunk))+`)`, stringArgs(chunk)...)
		out = append(out, found...)
		return err
	})
	return out, err
}

// EgressTenantDevices lists the devices of a user that have not signed out.
func (s *Store) EgressTenantDevices(ctx context.Context, tenantID string) ([]EgressDevice, error) {
	return s.egressDevices(ctx, `WHERE d.tenant_id = ? AND d.status = 'active' ORDER BY d.created_at DESC, d.id`, tenantID)
}

// DeviceMayReport reports whether deviceID belongs to tenantID and both are active.
func (s *Store) DeviceMayReport(ctx context.Context, deviceID, tenantID string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices d JOIN tenants t ON t.id = d.tenant_id
		WHERE d.id = ? AND d.tenant_id = ? AND d.status = 'active' AND t.status = 'active')`, deviceID, tenantID).Scan(&ok)
	return ok, err
}

// ActiveDevices returns those of the given devices that may report.
func (s *Store) ActiveDevices(ctx context.Context, deviceIDs []string) (map[string]bool, error) {
	devices, err := s.EgressDevices(ctx, deviceIDs)
	out := make(map[string]bool, len(devices))
	for _, d := range devices {
		if d.Active {
			out[d.ID] = true
		}
	}
	return out, err
}

// EgressViews lists who looked at exit addresses lately, newest first.
func (s *Store) EgressViews(ctx context.Context, limit int) ([]AuditLogView, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tenant_id, actor, action, target_type, target_id, detail, at
		FROM audit_logs WHERE action LIKE 'egress.view%' ORDER BY at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return s.auditRows(rows, []AuditLogView{})
}

// MissingAccounts returns those of the given accounts, of a pool or sold, that
// have been deleted.
func (s *Store) MissingAccounts(ctx context.Context, ids []string) ([]string, error) {
	return s.missing(ctx, `(SELECT id FROM accounts WHERE deleted_at=0 UNION ALL SELECT id FROM exclusive_accounts)`, ids)
}

// MissingTenants returns those of the given users that no longer exist.
func (s *Store) MissingTenants(ctx context.Context, tenantIDs []string) ([]string, error) {
	return s.missing(ctx, "tenants", tenantIDs)
}

func (s *Store) missing(ctx context.Context, table string, ids []string) ([]string, error) {
	var out []string
	err := forEachChunk(uniqueNonEmpty(ids), func(chunk []string) error {
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM `+table+` WHERE id IN (`+placeholders(len(chunk))+`)`, stringArgs(chunk)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		exists := make(map[string]bool, len(chunk))
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			exists[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range chunk {
			if !exists[id] {
				out = append(out, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
