package scheduler

import (
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

// blocked is true if OpenAI says that the account or its workspace is disabled.
// A login that merely stopped working is not enough: its owner may have changed
// the password.
func blocked(err error) bool {
	return oauth.ClassifyError(err, time.Now()).Status == oauth.HealthBanned
}

// endServerLogins has the server's logins of finished services revoked. The
// lock of each card keeps a renewal from slipping in between.
func (c *Coordinator) endServerLogins() {
	ids, err := c.store.EndedServerLogins()
	if err != nil {
		c.reportError("", "无法读取已结束服务的登录")
		return
	}
	for _, id := range ids {
		unlock := c.lockAccount(id)
		queued, err := c.store.EndServerLogin(id)
		unlock()
		if err != nil {
			c.reportError(id, "无法结束独享账号在服务器上的登录")
		} else if queued {
			c.WakeRevocations()
		}
	}
}
