package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// LocalState contains only grant metadata. Token material is confined to auth.json
// and the private, short-lived pending upload file.
type LocalState struct {
	GrantID           string `json:"grantId"`
	AccountID         string `json:"accountId"`
	Mode              string `json:"mode"` // share | lease
	Generation        int64  `json:"generation"`
	Email             string `json:"email"`
	PlanType          string `json:"planType"`
	ATExpiresAt       string `json:"atExpiresAt"`
	EndsAt            string `json:"endsAt"`
	LastRTHash        string `json:"lastRtHash"`
	ChatGPTAccountID  string `json:"chatgptAccountId"`
	ChatGPTUserID     string `json:"chatgptUserId"`
	Returning         bool   `json:"returning,omitempty"`
	ReturnUploadedGen int64  `json:"returnUploadedGen,omitempty"`
	ReturnWiped       bool   `json:"returnWiped,omitempty"`
	RestoredBackup    bool   `json:"restoredBackup,omitempty"`
}

// Daemon runs the resident mTLS WebSocket sync loop and the offline lease watcher.
type Daemon struct {
	ServerURL    string
	HTTPClient   *http.Client
	StateDir     string
	Writer       *CodexWriter
	WatchPeriod  time.Duration
	PullCheckSec time.Duration
	HeartbeatSec time.Duration

	// mu protects actor startup/shutdown and serializes standalone CLI operations.
	// While Run is active only the actor touches the fields below opCh.
	mu            sync.Mutex
	opCh          chan func()
	state         LocalState
	cachedShare   *CodexAuthTokens
	pendingUpload *hub.AgentMessage
	loadErr       error
	stateDirty    bool
	enqueue       func(hub.AgentMessage)
	httpReturning bool
}

func NewDaemon(serverURL string, hc *http.Client, stateDir string, codexHomes []string) *Daemon {
	d := &Daemon{
		ServerURL:    strings.TrimSuffix(serverURL, "/"),
		HTTPClient:   hc,
		StateDir:     stateDir,
		Writer:       NewCodexWriter(codexHomes, stateDir),
		WatchPeriod:  2 * time.Second,
		PullCheckSec: 30 * time.Second,
		HeartbeatSec: 15 * time.Second,
	}
	if err := d.loadLocalState(); err != nil {
		d.loadErr = fmt.Errorf("读取本地授权状态失败: %w", err)
		log.Print(d.loadErr)
	}
	return d
}

func (d *Daemon) stateFilePath() string {
	return filepath.Join(d.StateDir, "agent-state.json")
}

func (d *Daemon) pendingPath() string {
	return filepath.Join(d.StateDir, "pending-upload.json")
}

func (d *Daemon) loadLocalState() error {
	raw, err := readOptionalFile(d.stateFilePath())
	if err != nil {
		return err
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &d.state); err != nil {
			return err
		}
	}
	raw, err = readOptionalFile(d.pendingPath())
	if err != nil || raw == nil {
		return err
	}
	var p hub.AgentMessage
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	st := &d.state
	if st.Mode != store.GrantLease || st.GrantID == "" || p.GrantID != st.GrantID || p.AccountID != st.AccountID ||
		(p.Type != "rt_upload" && p.Type != "return_upload") || p.Generation < st.Generation {
		return errors.New("待上传队列与本地租约不匹配")
	}
	d.pendingUpload = &p
	// The queue is written first. A crash before the metadata rename must not
	// count this rotation twice. Never send its contents without rechecking disk.
	if p.Generation > st.Generation {
		// An older phase-1 confirmation cannot authorize wiping a new rotation.
		st.ReturnUploadedGen = 0
	}
	st.Generation, st.LastRTHash, st.ATExpiresAt = p.Generation, hashToken(p.RefreshToken), p.ATExpiresAt
	st.Returning = p.Type == "return_upload"
	return nil
}

func (d *Daemon) saveLocalStateLocked() error {
	raw, err := json.MarshalIndent(d.state, "", "  ")
	if err == nil {
		err = atomicWriteFile(d.stateFilePath(), raw, 0600)
	}
	d.stateDirty = err != nil
	return err
}

func (d *Daemon) clearPending() error {
	if err := removeFile(d.pendingPath()); err != nil {
		return err
	}
	d.pendingUpload = nil
	return nil
}

func (d *Daemon) clearState() error {
	if err := d.clearPending(); err != nil {
		return err
	}
	d.state, d.cachedShare, d.loadErr = LocalState{}, nil, nil
	return d.saveLocalStateLocked()
}

// ClearLocalState discards grant metadata and queued credentials after a local restore.
func (d *Daemon) ClearLocalState() (err error) {
	d.serial(func() { err = d.clearState() })
	return err
}

// serial runs a disk/state operation to completion. Network I/O is always
// outside the operation, including while the daemon is stopped.
func (d *Daemon) serial(op func()) {
	d.mu.Lock()
	if d.opCh == nil {
		defer d.mu.Unlock()
		op()
		return
	}
	done := make(chan struct{})
	d.opCh <- func() {
		op()
		close(done)
	}
	d.mu.Unlock()
	<-done
}

func (d *Daemon) CurrentState() (st LocalState) {
	d.serial(func() { st = d.state })
	return st
}

// The watcher stays alive across dial attempts, backoff and connection teardown.
func (d *Daemon) runOps(ops <-chan func(), done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(d.WatchPeriod)
	defer ticker.Stop()
	d.checkModeBRotation()
	for {
		select {
		case op, ok := <-ops:
			if !ok {
				return
			}
			op()
		case <-ticker.C:
			d.checkModeBRotation()
		}
	}
}

// Enroll registers this device using a one-time enrollment code and pins its client certificate.
func Enroll(ctx context.Context, serverURL string, hc *http.Client, code, name string, codexHomes []string) (deviceID, tenantName string, err error) {
	hostname, _ := os.Hostname()
	payload := map[string]any{
		"code":     strings.TrimSpace(code),
		"name":     strings.TrimSpace(name),
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"hostname": hostname,
		"appInfo":  DetectAppInfo(codexHomes),
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+"/agent/v1/register", bytes.NewReader(raw))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("注册失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		DeviceID   string `json:"deviceId"`
		TenantName string `json:"tenantName"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", err
	}
	return out.DeviceID, out.TenantName, nil
}

// FetchRemoteState calls GET /agent/v1/state.
func FetchRemoteState(ctx context.Context, serverURL string, hc *http.Client) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/agent/v1/state", nil)
	if err != nil {
		return nil, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 128*1024))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("查询失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	var out map[string]any
	return out, json.Unmarshal(body, &out)
}

// Run owns the credential actor until the last connection has shut down.
func (d *Daemon) Run(ctx context.Context) error {
	d.mu.Lock()
	if d.opCh != nil {
		d.mu.Unlock()
		return errors.New("Agent 已在运行")
	}
	if d.loadErr != nil {
		err := d.loadErr
		d.mu.Unlock()
		return err
	}
	d.opCh = make(chan func())
	done := make(chan struct{})
	go d.runOps(d.opCh, done)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		close(d.opCh)
		<-done
		d.opCh = nil
		d.mu.Unlock()
	}()

	backoff := time.Second
	for ctx.Err() == nil {
		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		conn, res, err := websocket.Dial(dialCtx, d.ServerURL+"/agent/v1/stream", &websocket.DialOptions{HTTPClient: d.HTTPClient})
		cancel()
		var status int
		if err == nil {
			backoff = time.Second
			var terminal bool
			terminal, err = d.serveConnection(ctx, conn)
			if terminal {
				return err
			}
		} else if res != nil {
			status = res.StatusCode
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch code := websocket.CloseStatus(err); {
		case code == hub.CloseCodeCertExpired || status == http.StatusForbidden:
			return certExpiredError()
		case code == hub.CloseCodeDeviceRevoked || status == http.StatusUnauthorized:
			if terminal := d.confirmRevocation(ctx); terminal != nil {
				return terminal
			}
		}
		log.Printf("连接服务端中断 (%v)，%v 后重试", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(30*time.Second, backoff*2)
	}
	return ctx.Err()
}

func certExpiredError() error {
	return errors.New("设备证书无效或已过期，托管凭据已保留，请运行 accts-agent renew")
}

// A failed handshake or close code alone never authorizes a destructive wipe.
func (d *Daemon) confirmRevocation(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.ServerURL+"/agent/v1/state", nil)
	if err != nil {
		return err
	}
	res, err := d.HTTPClient.Do(req)
	if err != nil {
		log.Printf("无法复核吊销状态，保留本地凭据: %v", err)
		return nil
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized:
		d.serial(func() { err = d.revoke() })
		return err
	case http.StatusForbidden:
		return certExpiredError()
	default:
		log.Printf("服务端未确认吊销 (HTTP %d)，保留本地凭据", res.StatusCode)
		return nil
	}
}

func (d *Daemon) revoke() error {
	_, err := d.Writer.WipeAndRestoreForGrant("")
	if err == nil {
		err = d.clearState()
	}
	if err != nil {
		return fmt.Errorf("设备已被吊销，清理托管凭据失败: %w", err)
	}
	return errors.New("设备已被吊销，已清除托管凭据")
}

func (d *Daemon) serveConnection(ctx context.Context, conn *websocket.Conn) (terminal bool, err error) {
	conn.SetReadLimit(2 << 20)
	sctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel(nil)
		conn.CloseNow()
		wg.Wait()
		d.serial(func() { d.enqueue = nil })
	}()

	// Never let a blocked socket stall the offline watcher. Reconnect on
	// backpressure and replay the durable queue after grant reconciliation.
	out := make(chan hub.AgentMessage, 32)
	enqueue := func(m hub.AgentMessage) {
		select {
		case out <- m:
		case <-sctx.Done():
		default:
			cancel(errors.New("发送队列已满"))
		}
	}
	d.serial(func() { d.enqueue = enqueue })
	wg.Go(func() {
		for {
			select {
			case <-sctx.Done():
				return
			case m := <-out:
				wctx, stop := context.WithTimeout(sctx, 10*time.Second)
				err := wsjson.Write(wctx, conn, m)
				stop()
				if err != nil {
					cancel(err)
					return
				}
			}
		}
	})
	wg.Go(func() {
		hb := time.NewTicker(d.HeartbeatSec)
		pull := time.NewTicker(d.PullCheckSec)
		defer hb.Stop()
		defer pull.Stop()
		heartbeat := func() {
			info := DetectAppInfo(d.Writer.Homes)
			st := d.CurrentState()
			enqueue(hub.AgentMessage{Type: "heartbeat", GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation, AppInfo: &info})
		}
		heartbeat()
		for {
			select {
			case <-sctx.Done():
				return
			case <-hb.C:
				heartbeat()
			case <-pull.C:
				d.serial(d.checkModeAFallback)
			}
		}
	})
	for {
		var msg hub.ServerMessage
		if err := wsjson.Read(sctx, conn, &msg); err != nil {
			if cause := context.Cause(sctx); cause != nil && websocket.CloseStatus(err) == -1 {
				err = cause
			}
			return false, err
		}
		d.serial(func() { err = d.handleMessage(msg) })
		if err != nil {
			return true, err
		}
	}
}

// handleMessage runs on the actor. Only an explicit revocation is terminal.
func (d *Daemon) handleMessage(msg hub.ServerMessage) error {
	switch msg.Type {
	case "welcome":
		log.Printf("已连接 Control Plane (deviceId=%s)", msg.DeviceID)
	case "token_push":
		reply, err := d.applyPush(msg)
		if err != nil {
			log.Printf("拒绝同步托管凭据: %v", err)
			reply = hub.AgentMessage{Type: "ack", GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation, Error: err.Error()}
		}
		d.enqueue(reply)
	case "grant_state":
		if err := d.reconcileGrant(msg); err != nil {
			log.Printf("同步授权状态失败: %v", err)
		}
	case "upload_ack":
		if !msg.OK {
			log.Printf("服务端未接受租约备份 (Gen #%d): %s", msg.Generation, msg.Error)
		} else if p := d.pendingUpload; p != nil && p.Type == "rt_upload" && msg.GrantID == p.GrantID && msg.Generation >= p.Generation {
			if err := d.clearPending(); err != nil {
				log.Printf("清除已确认的上传队列失败: %v", err)
			}
		}
	case "wipe":
		d.enqueue(d.wipe(msg))
	case "lease_return":
		d.leaseReturn(msg)
	case "return_uploaded":
		d.returnUploaded(msg)
	case "revoked":
		return d.revoke()
	}
	return nil
}

func (d *Daemon) wipe(msg hub.ServerMessage) hub.AgentMessage {
	restored, err := d.Writer.WipeAndRestoreForGrant(msg.GrantID)
	if err == nil && (d.state.GrantID == msg.GrantID || msg.GrantID == "" || d.state.GrantID == "") {
		err = d.clearState()
	}
	return wipeReply(msg, "wipe_ack", restored, err)
}

func wipeReply(msg hub.ServerMessage, kind string, restored bool, err error) hub.AgentMessage {
	ack := hub.AgentMessage{
		Type: kind, GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation,
		Wiped: err == nil, RestoredBackup: restored,
	}
	if err != nil {
		log.Printf("%s 失败: %v", kind, err)
		ack.Error = err.Error()
	}
	return ack
}

func (d *Daemon) checkModeAFallback() {
	st := d.state
	if st.Mode != store.GrantShare || st.GrantID == "" || st.Returning || d.httpReturning {
		return
	}
	if d.cachedShare != nil {
		if _, _, err := d.Writer.ReadPrimaryAuth(); errors.Is(err, os.ErrNotExist) {
			m, err := d.Writer.ReadPrimaryMarker()
			if err == nil && m.ManagedBy == managedBy && m.GrantID == st.GrantID && m.Phase == phaseManaged {
				// The primary marker says nothing about secondary homes.
				primary := NewCodexWriter([]string{d.Writer.PrimaryHome()}, d.StateDir)
				if err := primary.ApplyManagedAuth(st.GrantID, st.AccountID, st.Mode, st.Generation, *d.cachedShare); err != nil {
					log.Printf("恢复共享凭据失败: %v", err)
				}
			}
		}
	}
	if exp, err := time.Parse(time.RFC3339, st.ATExpiresAt); err == nil && time.Until(exp) < 30*time.Minute {
		d.enqueue(hub.AgentMessage{
			Type: "pull_request", GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation,
			Reason: "本地 AT 剩余不足 30 分钟，主动拉取最新令牌",
		})
	}
}

func (st *LocalState) updateMetadata(msg hub.ServerMessage) {
	st.Email = firstStr(msg.Email, st.Email)
	st.PlanType = firstStr(msg.PlanType, st.PlanType)
	st.EndsAt = firstStr(msg.EndsAt, st.EndsAt)
	ui := oauth.ExtractUserInfo(msg.IDToken, msg.AccessToken)
	st.ChatGPTAccountID = firstStr(msg.ChatGPTAccountID, ui.ChatGPTAccountID, st.ChatGPTAccountID)
	st.ChatGPTUserID = firstStr(msg.ChatGPTUserID, ui.ChatGPTUserID, st.ChatGPTUserID)
}

func (d *Daemon) applyPush(msg hub.ServerMessage) (hub.AgentMessage, error) {
	ack := hub.AgentMessage{Type: "ack", GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation, OK: true}
	if msg.GrantID == "" || d.httpReturning || d.state.ReturnWiped {
		return ack, errors.New("缺少授权 ID 或本地正在归还")
	}
	st := LocalState{
		GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Generation: msg.Generation,
		ATExpiresAt: msg.ATExpiresAt, LastRTHash: hashToken(strings.TrimSpace(msg.RefreshToken)),
	}
	st.updateMetadata(msg)
	if msg.Mode == store.GrantLease && d.state.GrantID == msg.GrantID && d.state.Mode == store.GrantLease {
		// Always look for a rotation before comparing generations, including
		// when the server claims it has newer credentials.
		d.state.updateMetadata(msg)
		if err := d.saveLocalStateLocked(); err != nil {
			return ack, err
		}
		request := ""
		if d.pendingUpload != nil || d.state.Generation > msg.Generation || d.state.Returning {
			request = "rt_upload"
		}
		upload, err := d.scanLease(request)
		if err != nil {
			return ack, err
		}
		if upload != nil {
			return *upload, nil
		}
		if msg.Generation == d.state.Generation {
			return ack, nil
		}
		st.ChatGPTAccountID, st.ChatGPTUserID = d.state.ChatGPTAccountID, d.state.ChatGPTUserID
	}
	if d.pendingUpload != nil || d.state.Returning {
		return ack, errors.New("上一租约仍有未确认的上传或归还")
	}
	tokens := CodexAuthTokens{IDToken: msg.IDToken, AccessToken: msg.AccessToken, RefreshToken: msg.RefreshToken, AccountID: st.ChatGPTAccountID}
	if msg.Mode == store.GrantShare {
		tokens.RefreshToken = vault.PlaceholderRefreshToken
	}
	if err := d.Writer.ApplyManagedAuth(msg.GrantID, msg.AccountID, msg.Mode, msg.Generation, tokens); err != nil {
		return ack, err
	}
	d.state, d.cachedShare = st, nil
	if msg.Mode == store.GrantShare {
		d.cachedShare = &tokens
	}
	return ack, d.saveLocalStateLocked()
}

func (d *Daemon) reconcileGrant(msg hub.ServerMessage) error {
	if msg.GrantID == "" || msg.GrantID != d.state.GrantID || msg.Mode != d.state.Mode {
		return nil
	}
	d.state.updateMetadata(msg)
	if err := d.saveLocalStateLocked(); err != nil {
		return err
	}
	if msg.Mode != store.GrantLease || d.httpReturning {
		return nil
	}
	if msg.Status == store.GrantStatusReturning || d.state.Returning {
		d.leaseReturn(msg)
		return nil
	}
	request := ""
	if d.pendingUpload != nil || d.state.Generation > msg.Generation || msg.RequestUpload {
		request = "rt_upload"
	}
	upload, err := d.scanLease(request)
	if err == nil && upload != nil {
		d.enqueue(*upload)
	}
	return err
}

// readLease is the only source of outbound token material. In particular,
// a persisted upload is never replayed blindly after a login change.
func (d *Daemon) readLease() (hub.AgentMessage, error) {
	st := d.state
	m, err := d.Writer.ReadPrimaryMarker()
	if err != nil {
		return hub.AgentMessage{}, fmt.Errorf("无法确认托管标记，拒绝上传: %w", err)
	}
	if st.GrantID == "" || st.Mode != store.GrantLease || m.ManagedBy != managedBy || m.GrantID != st.GrantID || m.Phase != phaseManaged {
		return hub.AgentMessage{}, errors.New("托管标记与当前租约不符，拒绝上传")
	}
	live, _, err := d.Writer.ReadPrimaryAuth()
	if err != nil {
		return hub.AgentMessage{}, fmt.Errorf("读取托管 auth.json 失败: %w", err)
	}
	t := live.Tokens
	rt := strings.TrimSpace(t.RefreshToken)
	if rt == "" || rt == vault.PlaceholderRefreshToken {
		return hub.AgentMessage{}, errors.New("缺少有效的托管刷新令牌，拒绝上传")
	}
	ui := oauth.ExtractUserInfo(t.IDToken, t.AccessToken)
	account := firstStr(strings.TrimSpace(t.AccountID), ui.ChatGPTAccountID)
	// The auth.json field must not mask a conflicting identity inside a JWT.
	conflict := func(id oauth.UserInfo) bool {
		return (id.ChatGPTAccountID != "" && id.ChatGPTAccountID != account) ||
			(st.ChatGPTUserID != "" && id.ChatGPTUserID != "" && id.ChatGPTUserID != st.ChatGPTUserID)
	}
	if (st.ChatGPTAccountID != "" && account != st.ChatGPTAccountID) ||
		(m.ChatGPTAccountID != "" && account != m.ChatGPTAccountID) ||
		conflict(ui) || (t.IDToken != "" && conflict(oauth.ExtractUserInfo("", t.AccessToken))) {
		return hub.AgentMessage{}, errors.New("Codex 可能已切换至个人或其他账号，账号或用户身份不匹配，拒绝上传")
	}
	exp := st.ATExpiresAt
	if ui.Exp > 0 {
		exp = store.FormatTime(ui.Exp)
	}
	return hub.AgentMessage{
		GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation,
		IDToken: t.IDToken, AccessToken: t.AccessToken, RefreshToken: rt,
		ChatGPTAccountID: account, ChatGPTUserID: firstStr(ui.ChatGPTUserID, st.ChatGPTUserID), ATExpiresAt: exp,
	}, nil
}

// scanLease stages a rotation or an explicit upload request. A poll with
// unchanged credentials returns nil. The queue is durable before any send.
func (d *Daemon) scanLease(request string) (*hub.AgentMessage, error) {
	upload, err := d.readLease()
	if err != nil {
		return nil, err
	}
	st := d.state
	hash := hashToken(upload.RefreshToken)
	if hash != st.LastRTHash {
		st.Generation++
		st.LastRTHash = hash
		st.ReturnUploadedGen = 0
	} else if request == "" {
		return nil, nil
	}
	st.Returning = st.Returning || request == "return_upload"
	st.ATExpiresAt = upload.ATExpiresAt
	upload.Type, upload.Generation = "rt_upload", st.Generation
	if st.Returning {
		upload.Type = "return_upload"
	}
	if d.pendingUpload == nil || *d.pendingUpload != upload {
		raw, err := json.Marshal(upload)
		if err != nil {
			return nil, err
		}
		if err := atomicWriteFile(d.pendingPath(), raw, 0600); err != nil {
			return nil, fmt.Errorf("持久化待上传凭据失败: %w", err)
		}
	}
	d.pendingUpload = &upload
	d.state = st
	if err := d.saveLocalStateLocked(); err != nil {
		return nil, err
	}
	return &upload, nil
}

func (d *Daemon) checkModeBRotation() {
	request := ""
	if d.stateDirty {
		// Retry a failed metadata rename even when the RT hasn't changed again.
		if err := d.saveLocalStateLocked(); err != nil {
			log.Printf("重试保存授权状态失败: %v", err)
		} else if d.pendingUpload != nil {
			request = d.pendingUpload.Type
		}
	}
	if d.state.Mode != store.GrantLease || d.state.GrantID == "" || d.state.ReturnWiped {
		return
	}
	upload, err := d.scanLease(request)
	if err != nil {
		log.Printf("检查租约轮换失败: %v", err)
		return
	}
	if upload != nil && d.enqueue != nil && !d.httpReturning {
		d.enqueue(*upload)
	}
}

func (d *Daemon) leaseReturn(msg hub.ServerMessage) {
	if msg.GrantID == "" {
		return
	}
	if msg.GrantID != d.state.GrantID {
		// A duplicate after restoration must never inspect the personal login.
		restored, err := d.Writer.WipeAndRestoreForGrant(msg.GrantID)
		d.enqueue(wipeReply(msg, "return_ack", restored, err))
		return
	}
	if d.state.Mode != store.GrantLease || d.httpReturning {
		return
	}
	if d.state.ReturnUploadedGen > 0 {
		msg.Generation = d.state.ReturnUploadedGen
		d.finishWSReturn(msg)
		return
	}
	upload, err := d.scanLease("return_upload")
	if err != nil {
		d.enqueue(wipeReply(msg, "return_ack", false, err))
		return
	}
	d.enqueue(*upload)
}

func (d *Daemon) returnUploaded(msg hub.ServerMessage) {
	p := d.pendingUpload
	if msg.GrantID == "" || msg.GrantID != d.state.GrantID || !d.state.Returning || d.httpReturning ||
		p == nil || p.Type != "return_upload" {
		return
	}
	if !msg.OK {
		log.Printf("服务端未确认归还，保留本地凭据: %s", msg.Error)
		return
	}
	if msg.Generation == 0 {
		msg.Generation = p.Generation
	}
	if msg.Generation < p.Generation {
		log.Printf("忽略过期的归还确认 (Gen #%d)", msg.Generation)
		return
	}
	d.finishWSReturn(msg)
}

func (d *Daemon) finishWSReturn(msg hub.ServerMessage) {
	newer, err := d.wipeForReturn(msg.Generation)
	if newer != nil {
		d.enqueue(*newer)
		return
	}
	restored := d.state.RestoredBackup
	if err == nil {
		err = d.clearState()
	}
	d.enqueue(wipeReply(msg, "return_ack", restored, err))
}

// wipeForReturn runs after phase 1 (or directly for a share). Record the
// server's acceptance before touching auth.json, then checkpoint the wipe so
// an interrupted HTTP confirmation can resume without reading a restored login.
func (d *Daemon) wipeForReturn(generation int64) (*hub.AgentMessage, error) {
	if d.state.ReturnWiped {
		return nil, nil
	}
	if d.state.Mode == store.GrantLease {
		if generation < d.state.Generation {
			return nil, errors.New("归还期间凭据再次轮换，请重新上传")
		}
		// Codex can rotate while the server is committing the upload. Do not
		// read a partially restored login on retry after a failed wipe.
		m, err := d.Writer.ReadPrimaryMarker()
		if err == nil && m.ManagedBy == managedBy && m.GrantID == d.state.GrantID && m.Phase == phaseManaged {
			newer, err := d.scanLease("")
			if newer != nil || (err != nil && !errors.Is(err, os.ErrNotExist)) {
				return newer, err
			}
		}
		d.state.ReturnUploadedGen = generation
	}
	d.state.Returning = true
	if err := d.saveLocalStateLocked(); err != nil {
		return nil, err
	}
	restored, err := d.Writer.WipeAndRestoreForGrant(d.state.GrantID)
	if err != nil {
		return nil, err
	}
	d.state.ReturnWiped, d.state.RestoredBackup = true, restored
	d.cachedShare = nil
	return nil, d.saveLocalStateLocked()
}

// VoluntaryReturn performs the same two phases as the stream. The actor is
// free to observe rotations and revocation while HTTP requests are in flight.
func (d *Daemon) VoluntaryReturn(ctx context.Context) error {
	var st LocalState
	var upload *hub.AgentMessage
	var err error
	d.serial(func() {
		st = d.state
		switch {
		case d.loadErr != nil:
			err = d.loadErr
		case st.GrantID == "":
			err = errors.New("当前没有活跃的托管授权")
		case d.httpReturning:
			err = errors.New("正在归还授权")
		case st.Mode == store.GrantLease:
			if st.ReturnUploadedGen == 0 && !st.ReturnWiped {
				upload, err = d.scanLease("return_upload")
			}
		case st.Mode != store.GrantShare:
			err = errors.New("未知的托管模式")
		}
		if err == nil {
			d.httpReturning = true
		}
	})
	if err != nil {
		return err
	}
	defer d.serial(func() { d.httpReturning = false })

	endpoint := d.ServerURL + "/agent/v1/lease/return/"
	generation := max(st.ReturnUploadedGen, st.Generation)
	if upload != nil {
		generation = upload.Generation
		_, err = postJSON(ctx, d.HTTPClient, endpoint+"upload", map[string]any{
			"grantId": upload.GrantID, "accountId": upload.AccountID, "generation": generation,
			"accessToken": upload.AccessToken, "refreshToken": upload.RefreshToken, "idToken": upload.IDToken,
			"chatgptAccountId": upload.ChatGPTAccountID, "chatgptUserId": upload.ChatGPTUserID, "atExpiresAt": upload.ATExpiresAt,
		})
		if err != nil {
			return fmt.Errorf("归还上传失败: %w", err)
		}
	}
	d.serial(func() {
		if d.state.GrantID != st.GrantID {
			err = errors.New("归还期间授权已变更")
			return
		}
		var newer *hub.AgentMessage
		newer, err = d.wipeForReturn(generation)
		if newer != nil {
			err = errors.New("归还期间凭据再次轮换，请重新上传")
		}
		st = d.state
	})
	if err != nil {
		return err
	}
	_, err = postJSON(ctx, d.HTTPClient, endpoint+"confirm", map[string]any{
		"grantId": st.GrantID, "accountId": st.AccountID, "generation": generation,
		"wiped": true, "restoredBackup": st.RestoredBackup,
	})
	if err != nil {
		return fmt.Errorf("归还确认失败: %w", err)
	}
	d.serial(func() {
		if d.state.GrantID == st.GrantID {
			err = d.clearState()
		}
	})
	return err
}

// postJSON returns status zero if the server's outcome is unknown. Never
// include a raw response body in errors for credential-bearing requests.
func postJSON(ctx context.Context, hc *http.Client, url string, payload any) (int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return res.StatusCode, nil
}

// RenewIdentity keeps both keys recoverable until the server has accepted
// the public certificate and the replacement is durable locally.
func RenewIdentity(ctx context.Context, serverURL string, hc *http.Client, identityPath string) (string, error) {
	pending := identityPath + ".pending"
	if _, err := os.Lstat(pending); err == nil {
		return "", fmt.Errorf("存在未完成的续期，请先核对并恢复 %s", pending)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	raw, certPEM, _, fp, err := GenerateIdentityPEM()
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(pending, raw, 0600); err != nil {
		return "", err
	}
	status, err := postJSON(ctx, hc, strings.TrimSuffix(serverURL, "/")+"/agent/v1/cert/renew", map[string]string{"newCertPem": certPEM})
	if err != nil {
		if status != 0 {
			return "", errors.Join(fmt.Errorf("证书续期失败: %w", err), removeFile(pending))
		}
		return "", fmt.Errorf("续期结果未知，已保留 %s: %w", pending, err)
	}
	if err := ReplaceIdentityPEM(identityPath, raw); err != nil {
		return "", fmt.Errorf("服务端已续期，请使用 %s 恢复设备证书: %w", pending, err)
	}
	return fp, removeFile(pending)
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}
