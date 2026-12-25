package agent

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// deviceRevoked asks the server whether it still knows this computer. Its 401
// says that it does not: with the computer it ended every grant and isolated
// the account of a lease, and nothing can be returned any more. Only that very
// answer counts, not one of something in between or no answer at all.
func (c *Core) deviceRevoked(ctx context.Context, grant string) bool {
	c.mu.Lock()
	server := c.cfg.ServerURL
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil || hc == nil {
		return false
	}
	defer hc.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/agent/v1/lease/return/receipt?grantId="+url.QueryEscape(grant), nil)
	if err != nil {
		return false
	}
	res, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return saysRevoked(res)
}

// saysRevoked recognizes the answer of the server to a computer that it does
// not know any more.
func saysRevoked(res *http.Response) bool {
	// A gateway may also return a JSON 401. Match only the complete answer of
	// the server, see TestAnswerToARevokedComputer of the server. A
	// truncated body or a second JSON value cannot authorize local cleanup.
	const answer = `{"error":"设备未登录或已被吊销"}`
	kind, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || res.StatusCode != http.StatusUnauthorized || !strings.Contains(res.Header.Get("Cache-Control"), "no-store") {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	return err == nil && len(body) <= 4096 && string(bytes.TrimSpace(body)) == answer
}

// settleRevoked retires what is left of hosting on a computer that the server
// has revoked, so that the person can sign in again. The own login goes back
// first, as always. The caller holds opMu.
func (c *Core) settleRevoked(ctx context.Context) {
	c.mu.Lock()
	d, device := c.daemon, c.cfg.DeviceID
	c.mu.Unlock()
	if d == nil || device == "" {
		return
	}
	c.lifeMu.Lock()
	grant := d.CurrentState().GrantID
	recorded := false
	if p := c.life.PendingReturn; p != nil {
		if p.DeviceID != device {
			c.lifeMu.Unlock()
			return
		}
		grant = p.GrantID
		recorded = p.ReceiptStatus == "revoked"
	}
	blocked := c.invalidLife || grant == "" && len(c.life.Conflicts) == 0 && c.desk.phase != "waiting_install"
	c.lifeMu.Unlock()
	if blocked || !recorded && !c.deviceRevoked(ctx, grant) {
		return
	}
	c.stopDaemonLocked()
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	st := d.CurrentState()
	if st.GrantID != "" && st.GrantID != grant {
		return
	}
	c.life.Epoch++
	c.life.Intent, c.life.TargetGrant = "stopped", nil
	// Journal the verdict before detaching a marker or retiring private files.
	// Restart can then finish even if the last state write failed.
	// Installation writes the marker before local state. When interrupted
	// there, the confirmed device verdict still needs a journal entry.
	if grant == "" && c.life.PendingReturn == nil {
		for _, h := range c.lifeHomes() {
			m, err := ReadMarker(h)
			if err == nil && m.ManagedBy == managedBy && m.Mode == "lease" && m.GrantID != "" && m.AccountID != "" {
				grant = m.GrantID
				c.queueReturn(LocalState{GrantID: grant, AccountID: m.AccountID}, "stop")
				break
			}
		}
	}
	c.queueReturn(st, "stop")
	if p := c.life.PendingReturn; p != nil {
		if p.DeviceID != device || p.GrantID != grant || st.GrantID != "" && st.AccountID != p.AccountID {
			return
		}
		p.ReceiptStatus = "revoked"
	}
	if c.saveLife() != nil || c.cleanup(d, true) != nil || len(c.life.Conflicts) != 0 || c.life.Op != nil || d.keepPark() != nil || d.ClearLocalState() != nil {
		return // whatever is in the way shows itself, and the next time goes on
	}
	c.life.PendingReturn = nil
	if c.saveLife() != nil {
		return
	}
	// Nothing is left to install or clean. A personal login made during
	// the wait can also complete cleanup without ever asking the app to quit.
	if c.desk.phase == "waiting_install" || c.desk.phase == "waiting_cleanup" {
		c.desk.phase, c.desk.personal, c.desk.cloud, c.desk.retry = "", "", "", false
		c.desk.firstLease = nil
		c.reopenSoonLocked()
	}
	c.mu.Lock()
	c.supersedeGrantReadsLocked()
	c.connectionState = "revoked"
	c.cards.nudge()
	c.cloudGrants = []store.DeviceGrantView{}
	c.swapState = RemoteSwapState{}
	c.forgetCardsLocked()
	c.budgets, c.budgetCleanup = nil, nil
	c.lastError = errDeviceRevoked.Error()
	c.appendLogLocked("revoked", errDeviceRevoked.Error())
	c.mu.Unlock()
}

// keepPark moves the last token of a lease aside, where nothing looks for it. A
// server that was set back to an old backup does not know the computer either,
// and then this is the only copy.
func (d *Daemon) keepPark() error {
	raw, err := readOptionalFile(d.offlineParkPath())
	if err == nil && raw == nil {
		raw, err = readOptionalFile(d.pendingPath())
	}
	if err != nil || raw == nil {
		return err
	}
	return atomicWriteFile(d.keptParkPath(), raw, 0600)
}

func (d *Daemon) keptParkPath() string { return filepath.Join(d.StateDir, "offline-park.revoked.json") }

// dropRevoked retires this device's card files even if nobody signs in again.
// A generic refusal is not enough. As for hosting, require the server's
// explicit verdict and recheck the identity after waiting for other work.
func (k *cardKeeper) dropRevoked(ctx context.Context) {
	c := k.c
	c.mu.Lock()
	device, gen, state := c.cfg.DeviceID, c.identityGen, c.connectionState
	c.mu.Unlock()
	if device == "" || (state != "revoked" && state != "cert_expired" && state != "login_required") {
		return
	}
	if len(k.files.list()) == 0 || state != "revoked" && !c.deviceRevoked(ctx, "") {
		return
	}
	k.work.Lock()
	defer k.work.Unlock()
	c.mu.Lock()
	current := c.identityGen == gen && c.cfg.DeviceID == device && c.connectionState == state
	c.mu.Unlock()
	if !current {
		return
	}
	gone := slices.DeleteFunc(k.files.list(), func(l cardLogin) bool { return l.DeviceID != device })
	k.end(ctx, gone, true)
}
