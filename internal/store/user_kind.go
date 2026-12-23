package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Before user_kind, owners could return to pool mode after their last card
// expired. Preserve those settings for recovery before detaching old bindings.
// Existing grants must still go through their normal release/return lifecycle.
func migrateExclusiveOwners(tx *sql.Tx) error {
	_, err := tx.Exec(`
        INSERT INTO meta(key,value)
        SELECT 'exclusive.previous_access.'||t.id,
            json_object('accessMode',access_mode,'singleAccountId',single_account_id,'currentAccountId',current_account_id,
                'pools',(SELECT json_group_array(json_object('poolId',pool_id,'expiresAt',expires_at))
                         FROM tenant_pools WHERE tenant_id=t.id))
        FROM tenants t WHERE id IN (SELECT tenant_id FROM exclusive_accounts)
          AND (access_mode<>'pool_free' OR single_account_id<>'' OR current_account_id<>''
               OR EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=t.id));
        UPDATE tenants SET user_kind='exclusive',access_mode='pool_free',single_account_id='',current_account_id=''
        WHERE id IN (SELECT tenant_id FROM exclusive_accounts);
        DELETE FROM tenant_pools WHERE tenant_id IN (SELECT id FROM tenants WHERE user_kind='exclusive');`)
	return err
}

// TenantUserKind reads only the user kind, without a write transaction.
func (s *Store) TenantUserKind(tenant string) (string, error) {
	var kind string
	err := s.db.QueryRow(`SELECT user_kind FROM tenants WHERE id=?`, tenant).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return kind, err
}

// Check the existing bindings before replacing them. Sending pools:[] in the
// same update cannot bypass the explicit release step.
func (s *Store) applyUserKindTx(tx *sql.Tx, id string, in TenantInput, old string, pools []TenantPoolInput, actor string, now int64) error {
	kind := in.UserKind
	if kind == "" {
		kind = old
	}
	switch kind {
	case UserKindPool:
		if old != kind {
			var live bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts WHERE tenant_id=? AND ends_at>?)`, id, now).Scan(&live); err != nil {
				return err
			}
			if live {
				return fmt.Errorf("%w: 请先等待或撤销其独享账号", ErrConflict)
			}
			var ordered bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE tenant_id=? AND effect='exclusive' AND status IN ('queued','active','aftersale'))`, id).Scan(&ordered); err != nil {
				return err
			}
			if ordered {
				return fmt.Errorf("%w: 该用户还有未完成的独享订单，请先处理订单", ErrConflict)
			}
			if _, err := tx.Exec(`UPDATE tenants SET user_kind='pool',exclusive_auto_chosen=(exclusive_auto_chosen=1 AND exclusive_auto_switch=0),exclusive_auto_switch=0,exclusive_current_id='' WHERE id=?`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE devices SET exclusive_current_id='' WHERE tenant_id=?`, id); err != nil {
				return err
			}
		}
		if in.ExclusiveAutoSwitch != nil && *in.ExclusiveAutoSwitch {
			return errNotExclusive
		}
		return nil
	case UserKindExclusive:
		if old != kind {
			var busy bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE tenant_id=? AND status IN ('active','standby','returning'))
                OR EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=? AND (expires_at=0 OR expires_at>?))`, id, id, now).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return fmt.Errorf("%w: 请先释放旧设备授权并解绑未到期号池", ErrConflict)
			}
		}
		if len(pools) > 0 || (in.Mode != nil && (strings.TrimSpace(in.Mode.SingleAccountID) != "" || (in.Mode.AccessMode != "" && in.Mode.AccessMode != AccessPoolFree))) {
			return fmt.Errorf("%w: 个人独享用户不能绑定号池或旧单账号", ErrConflict)
		}
		if old != kind {
			if _, err := tx.Exec(`DELETE FROM tenant_pools WHERE tenant_id=?`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE tenants SET user_kind='exclusive',access_mode='pool_free',single_account_id='',current_account_id='' WHERE id=?`, id); err != nil {
				return err
			}
			if err := cancelBudgetResumesTx(tx, id); err != nil {
				return err
			}
			// Pool budgets cannot apply to exclusive cards. An administrator
			// can still read or edit the retired rules.
			if _, err := tx.Exec(`UPDATE budget_rules SET state='off',version=version+1 WHERE tenant_id=? AND state<>'off'`, id); err != nil {
				return err
			}
		}
		if in.ExclusiveAutoSwitch != nil {
			return s.setExclusiveAutoTx(tx, id, *in.ExclusiveAutoSwitch, actor, now)
		}
		return nil
	default:
		return fmt.Errorf("%w: 无效的用户类型", ErrInvalid)
	}
}
