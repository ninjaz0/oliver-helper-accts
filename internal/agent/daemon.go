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

// LocalState persists the agent's current managed grant metadata (never stores raw tokens in plaintext state file).
type LocalState struct {
	GrantID     string `json:"grantId"`
	AccountID   string `json:"accountId"`
	Mode        string `json:"mode"` // share | lease
	Generation  int64  `json:"generation"`
	Email       string `json:"email"`
	PlanType    string `json:"planType"`
	ATExpiresAt string `json:"atExpiresAt"`
	EndsAt      string `json:"endsAt"`
	LastRTHash  string `json:"lastRtHash"`
}

// Daemon runs the resident mTLS WebSocket sync loop, Mode A pull fallback, and Mode B RT file watcher.
type Daemon struct {
	ServerURL    string // https://host:port
	HTTPClient   *http.Client
	StateDir     string
	Writer       *CodexWriter
	WatchPeriod  time.Duration
	PullCheckSec time.Duration
	HeartbeatSec time.Duration

	mu            sync.Mutex
	state         LocalState
	cachedShare   *CodexAuthTokens
	pendingUpload *hub.AgentMessage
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
	d.loadLocalState()
	return d
}

func (d *Daemon) stateFilePath() string {
	return filepath.Join(d.StateDir, "agent-state.json")
}

func (d *Daemon) loadLocalState() {
	raw, err := os.ReadFile(d.stateFilePath())
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &d.state)
}

func (d *Daemon) saveLocalStateLocked() {
	raw, _ := json.MarshalIndent(d.state, "", "  ")
	_ = atomicWriteFile(d.stateFilePath(), raw, 0600)
}

// CurrentState returns a copy of the current local managed state.
func (d *Daemon) CurrentState() LocalState {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state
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

// VoluntaryReturn uploads the latest auth.json to /agent/v1/lease/return, wipes local managed files,
// and restores any stashed personal credentials.
func (d *Daemon) VoluntaryReturn(ctx context.Context) error {
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()

	payload := map[string]any{
		"grantId":    st.GrantID,
		"accountId":  st.AccountID,
		"generation": st.Generation,
	}
	if st.Mode == store.GrantLease {
		if live, _, err := d.Writer.ReadPrimaryAuth(); err == nil && live.Tokens.RefreshToken != "" && live.Tokens.RefreshToken != vault.PlaceholderRefreshToken {
			gen := st.Generation
			if hashToken(live.Tokens.RefreshToken) != st.LastRTHash {
				gen++
			}
			payload["generation"] = gen
			payload["accessToken"] = live.Tokens.AccessToken
			payload["refreshToken"] = live.Tokens.RefreshToken
			payload["idToken"] = live.Tokens.IDToken
			payload["chatgptAccountId"] = live.Tokens.AccountID
			if exp := oauth.ExtractAccessTokenExp(live.Tokens.AccessToken, 0, time.Now()); exp > 0 {
				payload["atExpiresAt"] = store.FormatTime(exp)
			}
		}
	}

	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.ServerURL+"/agent/v1/lease/return", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("归还失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}

	_, wipeErr := d.Writer.WipeAndRestore()
	d.mu.Lock()
	d.state = LocalState{}
	d.cachedShare = nil
	d.pendingUpload = nil
	d.saveLocalStateLocked()
	d.mu.Unlock()
	return wipeErr
}

// Run runs the persistent agent connection and watchers until ctx is cancelled or the device is revoked.
func (d *Daemon) Run(ctx context.Context) error {
	wsEndpoint := "wss" + strings.TrimPrefix(d.ServerURL, "https") + "/agent/v1/stream"
	if strings.HasPrefix(d.ServerURL, "http://") {
		wsEndpoint = "ws" + strings.TrimPrefix(d.ServerURL, "http") + "/agent/v1/stream"
	}

	backoff := time.Second
	for ctx.Err() == nil {
		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		conn, res, err := websocket.Dial(dialCtx, wsEndpoint, &websocket.DialOptions{HTTPClient: d.HTTPClient})
		cancel()

		if err != nil {
			if res != nil && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
				_, _ = d.Writer.WipeAndRestore()
				return errors.New("设备未注册、证书无效或已被吊销，已清除托管凭据")
			}
			log.Printf("连接服务端失败 (%v)，%v 后重试...", err, backoff)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff = min(30*time.Second, backoff*2)
			continue
		}

		backoff = time.Second
		revoked, sessionErr := d.serveConnection(ctx, conn)
		conn.CloseNow()
		if revoked {
			return sessionErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if websocket.CloseStatus(sessionErr) == websocket.StatusPolicyViolation {
			_, _ = d.Writer.WipeAndRestore()
			return errors.New("设备已被吊销，已清除本地托管凭据")
		}
		log.Printf("长连接断开 (%v)，%v 后重连...", sessionErr, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(30*time.Second, backoff*2)
	}
	return ctx.Err()
}

func (d *Daemon) serveConnection(ctx context.Context, conn *websocket.Conn) (revoked bool, err error) {
	conn.SetReadLimit(2 << 20)
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	outCh := make(chan hub.AgentMessage, 32)
	enqueue := func(m hub.AgentMessage) {
		select {
		case outCh <- m:
		case <-sctx.Done():
		}
	}

	// Flush any pending Mode B RT upload buffered while offline.
	d.mu.Lock()
	if d.pendingUpload != nil {
		enqueue(*d.pendingUpload)
	}
	d.mu.Unlock()

	// Writer goroutine
	writeErrCh := make(chan error, 1)
	go func() {
		for {
			select {
			case <-sctx.Done():
				writeErrCh <- nil
				return
			case m := <-outCh:
				wctx, wcancel := context.WithTimeout(sctx, 10*time.Second)
				werr := wsjson.Write(wctx, conn, m)
				wcancel()
				if werr != nil {
					writeErrCh <- werr
					cancel()
					return
				}
			}
		}
	}()

	// Background heartbeat + Mode A fallback pull + Mode B auth.json watcher
	go func() {
		hbTicker := time.NewTicker(d.HeartbeatSec)
		watchTicker := time.NewTicker(d.WatchPeriod)
		pullTicker := time.NewTicker(d.PullCheckSec)
		defer hbTicker.Stop()
		defer watchTicker.Stop()
		defer pullTicker.Stop()

		sendHB := func() {
			st := d.CurrentState()
			appInfo := DetectAppInfo(d.Writer.Homes)
			enqueue(hub.AgentMessage{
				Type:       "heartbeat",
				GrantID:    st.GrantID,
				AccountID:  st.AccountID,
				Generation: st.Generation,
				AppInfo:    &appInfo,
			})
		}
		sendHB()

		for {
			select {
			case <-sctx.Done():
				return
			case <-hbTicker.C:
				sendHB()
			case <-watchTicker.C:
				d.checkModeBRotation(enqueue)
			case <-pullTicker.C:
				d.checkModeAFallback(enqueue)
			}
		}
	}()

	// Reader loop
	for {
		var msg hub.ServerMessage
		if rerr := wsjson.Read(sctx, conn, &msg); rerr != nil {
			cancel()
			<-writeErrCh
			return false, rerr
		}
		switch msg.Type {
		case "welcome":
			log.Printf("已连接 Control Plane (deviceId=%s)", msg.DeviceID)

		case "ping":
			// keepalive

		case "token_push":
			tokens := CodexAuthTokens{
				IDToken:      msg.IDToken,
				AccessToken:  msg.AccessToken,
				RefreshToken: msg.RefreshToken,
				AccountID:    msg.ChatGPTAccountID,
			}
			applyErr := d.Writer.ApplyManagedAuth(msg.GrantID, msg.AccountID, msg.Mode, msg.Generation, tokens)
			if applyErr != nil {
				log.Printf("写入 auth.json 失败: %v", applyErr)
				enqueue(hub.AgentMessage{
					Type:       "ack",
					GrantID:    msg.GrantID,
					AccountID:  msg.AccountID,
					Generation: msg.Generation,
					OK:         false,
					Error:      applyErr.Error(),
				})
				continue
			}
			d.mu.Lock()
			d.state = LocalState{
				GrantID:     msg.GrantID,
				AccountID:   msg.AccountID,
				Mode:        msg.Mode,
				Generation:  msg.Generation,
				Email:       msg.Email,
				PlanType:    msg.PlanType,
				ATExpiresAt: msg.ATExpiresAt,
				EndsAt:      msg.EndsAt,
				LastRTHash:  hashToken(msg.RefreshToken),
			}
			if msg.Mode == store.GrantShare {
				cp := tokens
				cp.RefreshToken = vault.PlaceholderRefreshToken
				d.cachedShare = &cp
			} else {
				d.cachedShare = nil
			}
			d.pendingUpload = nil
			d.saveLocalStateLocked()
			d.mu.Unlock()

			log.Printf("已同步凭据 [%s] %s (Gen #%d)", msg.Mode, msg.Email, msg.Generation)
			enqueue(hub.AgentMessage{
				Type:       "ack",
				GrantID:    msg.GrantID,
				AccountID:  msg.AccountID,
				Generation: msg.Generation,
				OK:         true,
			})

		case "wipe":
			restored, werr := d.Writer.WipeAndRestore()
			if werr != nil {
				log.Printf("清理托管凭据出错: %v", werr)
			}
			d.mu.Lock()
			d.state = LocalState{}
			d.cachedShare = nil
			d.pendingUpload = nil
			d.saveLocalStateLocked()
			d.mu.Unlock()
			log.Printf("已执行 wipe (%s)，已恢复个人备份=%t", msg.Reason, restored)
			enqueue(hub.AgentMessage{
				Type:           "wipe_ack",
				GrantID:        msg.GrantID,
				AccountID:      msg.AccountID,
				Wiped:          true,
				RestoredBackup: restored,
			})

		case "lease_return":
			ackMsg := d.handleLeaseReturn(msg)
			enqueue(ackMsg)

		case "revoked":
			restored, _ := d.Writer.WipeAndRestore()
			d.mu.Lock()
			d.state = LocalState{}
			d.cachedShare = nil
			d.pendingUpload = nil
			d.saveLocalStateLocked()
			d.mu.Unlock()
			cancel()
			<-writeErrCh
			return true, fmt.Errorf("设备已被吊销 (%s)，已清除本地凭据 (恢复备份=%t)", msg.Reason, restored)
		}
	}
}

func (d *Daemon) checkModeBRotation(enqueue func(hub.AgentMessage)) {
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()

	if st.Mode != store.GrantLease || st.GrantID == "" {
		return
	}
	live, _, err := d.Writer.ReadPrimaryAuth()
	if err != nil || live == nil {
		return
	}
	rt := strings.TrimSpace(live.Tokens.RefreshToken)
	if rt == "" || rt == vault.PlaceholderRefreshToken {
		return
	}
	rtHash := hashToken(rt)

	d.mu.Lock()
	if d.state.Mode != store.GrantLease || d.state.GrantID != st.GrantID || rtHash == d.state.LastRTHash {
		d.mu.Unlock()
		return
	}
	d.state.Generation++
	d.state.LastRTHash = rtHash
	exp := oauth.ExtractAccessTokenExp(live.Tokens.AccessToken, 0, time.Now())
	if exp > 0 {
		d.state.ATExpiresAt = store.FormatTime(exp)
	}
	upload := hub.AgentMessage{
		Type:             "rt_upload",
		GrantID:          d.state.GrantID,
		AccountID:        d.state.AccountID,
		Generation:       d.state.Generation,
		AccessToken:      live.Tokens.AccessToken,
		RefreshToken:     rt,
		IDToken:          live.Tokens.IDToken,
		ChatGPTAccountID: live.Tokens.AccountID,
		ATExpiresAt:      d.state.ATExpiresAt,
	}
	d.pendingUpload = &upload
	d.saveLocalStateLocked()
	d.mu.Unlock()

	log.Printf("检测到租约设备 RT 轮换，正在回传服务端备份 (Gen #%d)", upload.Generation)
	enqueue(upload)
}

func (d *Daemon) checkModeAFallback(enqueue func(hub.AgentMessage)) {
	d.mu.Lock()
	st := d.state
	cached := d.cachedShare
	d.mu.Unlock()

	if st.Mode != store.GrantShare || st.GrantID == "" {
		return
	}
	// Self-heal if auth.json was removed externally while share grant is active.
	if cached != nil {
		if _, _, err := d.Writer.ReadPrimaryAuth(); errors.Is(err, os.ErrNotExist) {
			_ = d.Writer.ApplyManagedAuth(st.GrantID, st.AccountID, st.Mode, st.Generation, *cached)
		}
	}
	if st.ATExpiresAt != "" {
		if expTime, err := time.Parse(time.RFC3339, st.ATExpiresAt); err == nil {
			if time.Until(expTime) < 30*time.Minute {
				enqueue(hub.AgentMessage{
					Type:       "pull_request",
					GrantID:    st.GrantID,
					AccountID:  st.AccountID,
					Generation: st.Generation,
					Reason:     "本地 AT 剩余不足 30 分钟，主动拉取最新令牌",
				})
			}
		}
	}
}

func (d *Daemon) handleLeaseReturn(msg hub.ServerMessage) hub.AgentMessage {
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()

	gen := st.Generation
	ack := hub.AgentMessage{
		Type:       "return_ack",
		GrantID:    msg.GrantID,
		AccountID:  msg.AccountID,
		Generation: gen,
		Wiped:      true,
	}

	// Capture any final on-disk RT rotation before wiping!
	if live, _, err := d.Writer.ReadPrimaryAuth(); err == nil && live != nil {
		rt := strings.TrimSpace(live.Tokens.RefreshToken)
		if rt != "" && rt != vault.PlaceholderRefreshToken {
			if hashToken(rt) != st.LastRTHash {
				gen++
			}
			ack.Generation = gen
			ack.AccessToken = live.Tokens.AccessToken
			ack.RefreshToken = rt
			ack.IDToken = live.Tokens.IDToken
			ack.ChatGPTAccountID = live.Tokens.AccountID
			if exp := oauth.ExtractAccessTokenExp(live.Tokens.AccessToken, 0, time.Now()); exp > 0 {
				ack.ATExpiresAt = store.FormatTime(exp)
			}
		}
	}

	restored, err := d.Writer.WipeAndRestore()
	if err != nil {
		log.Printf("归还租约清理本地文件出错: %v", err)
	}
	ack.RestoredBackup = restored

	d.mu.Lock()
	d.state = LocalState{}
	d.cachedShare = nil
	d.pendingUpload = nil
	d.saveLocalStateLocked()
	d.mu.Unlock()

	log.Printf("已完成租约归还，上传最终代际 Gen #%d 并清空本地 auth.json (恢复备份=%t)", ack.Generation, restored)
	return ack
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}
