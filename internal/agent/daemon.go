package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// LocalState contains only grant metadata. Token material is confined to auth.json
// and the private, short-lived pending upload file.
type LocalState struct {
	ManagedHomesSHA   string       `json:"managedHomesSha,omitempty"`
	Cleanup           *cleanupPlan `json:"cleanup,omitempty"`
	GrantID           string       `json:"grantId"`
	AccountID         string       `json:"accountId"`
	Mode              string       `json:"mode"` // share | lease
	Generation        int64        `json:"generation"`
	DeviceSeq         int64        `json:"deviceSeq,omitempty"`
	Email             string       `json:"email"`
	PlanType          string       `json:"planType"`
	ATExpiresAt       string       `json:"atExpiresAt"`
	EndsAt            string       `json:"endsAt"`
	LastRTHash        string       `json:"lastRtHash"`
	ChatGPTAccountID  string       `json:"chatgptAccountId"`
	ChatGPTUserID     string       `json:"chatgptUserId"`
	PausedCloud       bool         `json:"pausedCloud,omitempty"`
	OfflineWiped      bool         `json:"offlineWiped,omitempty"`
	Returning         bool         `json:"returning,omitempty"`
	ReturnUploadedGen int64        `json:"returnUploadedGen,omitempty"`
	ReturnWiped       bool         `json:"returnWiped,omitempty"`
	RestoredBackup    bool         `json:"restoredBackup,omitempty"`
}

// OfflinePark durably holds Mode B lease credentials (including any offline-rotated RT)
// while auth.json is temporarily cleared during prolonged disconnect or normal app exit.
type OfflinePark struct {
	GrantID          string          `json:"grantId"`
	AccountID        string          `json:"accountId"`
	Generation       int64           `json:"generation"`
	ChatGPTAccountID string          `json:"chatgptAccountId"`
	ChatGPTUserID    string          `json:"chatgptUserId"`
	ATExpiresAt      string          `json:"atExpiresAt"`
	ParkedAt         string          `json:"parkedAt"`
	Tokens           CodexAuthTokens `json:"tokens"`
}

// DaemonEvent carries sanitized, non-sensitive lifecycle updates for local UI clients.
type DaemonEvent struct {
	Kind      string `json:"kind"` // connection | grant | offline_wiped | desktop_restarted | desktop_restart_failed | return_progress | personal_switch | personal_detected | revoked | cert_expired | log
	State     string `json:"state,omitempty"`
	Stage     string `json:"stage,omitempty"` // uploading | wiping | confirming | done | failed
	Detail    string `json:"detail,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	At        string `json:"at"`
}

// Daemon owns the hosted login on disk. Core runs its connection.
type Daemon struct {
	ServerURL        string
	HTTPClient       *http.Client
	BearerToken      string
	StateDir         string
	Writer           *CodexWriter
	Desktop          *DesktopManager
	WatchPeriod      time.Duration
	HeartbeatSec     time.Duration
	HeartbeatTimeout time.Duration
	Now              func() time.Time
	OnEvent          func(DaemonEvent)
	// PersonalStash, when set, automatically saves any unmanaged live personal login
	// into personal-stash.json right before a managed push overwrites auth.json.
	PersonalStash *PersonalStash

	// mu protects the fields below, see serial.
	mu             sync.Mutex
	pullV2         chan struct{}
	state          LocalState
	cachedShare    *CodexAuthTokens
	pendingUpload  *hub.AgentMessage
	offlinePark    *OfflinePark
	loadErr        error
	stateDirty     bool
	personalSwitch bool
	returnStage    string
}

func NewDaemon(serverURL string, hc *http.Client, stateDir string, codexHomes []string) *Daemon {
	d := &Daemon{
		ServerURL:        strings.TrimSuffix(serverURL, "/"),
		HTTPClient:       hc,
		StateDir:         stateDir,
		Writer:           NewCodexWriter(codexHomes, stateDir),
		Desktop:          NewDesktopManager(nil),
		WatchPeriod:      2 * time.Second,
		HeartbeatSec:     15 * time.Second,
		HeartbeatTimeout: 8 * time.Second,
		Now:              time.Now,
	}
	if err := d.loadLocalState(); err != nil {
		d.loadErr = fmt.Errorf("读取本地授权状态失败: %w", err)
		log.Print(d.loadErr)
	}
	return d
}

func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Daemon) heartbeatTimeout() time.Duration {
	if d.HeartbeatTimeout > 0 {
		return d.HeartbeatTimeout
	}
	return 8 * time.Second
}

func (d *Daemon) stateFilePath() string {
	return filepath.Join(d.StateDir, "agent-state.json")
}

func (d *Daemon) pendingPath() string {
	return filepath.Join(d.StateDir, "pending-upload.json")
}

func (d *Daemon) offlineParkPath() string {
	return filepath.Join(d.StateDir, "offline-park.json")
}

func (d *Daemon) clearOfflinePark() error {
	if err := removeFile(d.offlineParkPath()); err != nil {
		return err
	}
	d.offlinePark = nil
	return nil
}

func (d *Daemon) desktopRun(immediate bool, mutate func() error) error {
	return d.desktopRunWithInterrupt(immediate, true, mutate)
}

func (d *Daemon) desktopRunWithInterrupt(immediate, interrupt bool, mutate func() error) error {
	mgr := d.Desktop
	if mgr == nil {
		return mutate()
	}
	mgr.SetOnRestart(func(apps []DesktopApp, err error) {
		if err != nil {
			d.emit(DaemonEvent{Kind: "desktop_restart_failed", Detail: oauth.SanitizeError(err)})
			return
		}
		if names := FormatDesktopAppNames(apps); names != "" {
			d.emit(DaemonEvent{Kind: "desktop_restarted", Detail: "已重启 " + names})
		}
	})
	return mgr.RunWithInterrupt(immediate, interrupt, mutate)
}

func (d *Daemon) loadLocalState() error {
	raw, err := readOptionalFile(d.stateFilePath())
	if err != nil {
		return err
	}
	if raw != nil {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return errors.New(badState)
		}
		if err := json.Unmarshal(raw, &d.state); err != nil {
			return err
		}
		if !validState(d.state) {
			return errors.New(badState)
		}
	}
	if parkRaw, err := readOptionalFile(d.offlineParkPath()); err != nil {
		return err
	} else if parkRaw != nil {
		var park OfflinePark
		if err := json.Unmarshal(parkRaw, &park); err != nil {
			return fmt.Errorf("解析 offline-park.json 失败: %w", err)
		}
		if d.state.Mode == store.GrantLease && d.state.GrantID != "" &&
			park.GrantID == d.state.GrantID && park.AccountID == d.state.AccountID &&
			strings.TrimSpace(park.Tokens.RefreshToken) != "" {
			d.offlinePark = &park
			if park.Generation > d.state.Generation {
				d.state.Generation = park.Generation
				d.state.LastRTHash = hashToken(park.Tokens.RefreshToken)
				if park.ATExpiresAt != "" {
					d.state.ATExpiresAt = park.ATExpiresAt
				}
			}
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
	if d.offlinePark != nil && p.GrantID == st.GrantID && p.AccountID == st.AccountID && p.Generation < d.offlinePark.Generation {
		// Parked after one more rotation. The park replaces this entry when it
		// is sent, and refusing to load would leave no command that works.
		return nil
	}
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
	if d.Writer != nil {
		if err := d.Writer.checkPendingPush(); err != nil {
			return err
		}
	}
	if d.Writer != nil && d.Writer.beforeWrite != nil {
		if err := d.Writer.beforeWrite(d.stateFilePath()); err != nil {
			d.stateDirty = true
			return err
		}
	}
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

func (d *Daemon) emit(ev DaemonEvent) {
	if d.OnEvent == nil {
		return
	}
	if ev.At == "" {
		ev.At = time.Now().UTC().Format(time.RFC3339)
	}
	d.OnEvent(ev)
}

func (d *Daemon) clearState() error {
	if err := d.clearPending(); err != nil {
		return err
	}
	if err := d.clearOfflinePark(); err != nil {
		return err
	}
	old := d.state
	d.state = LocalState{}
	if err := d.saveLocalStateLocked(); err != nil {
		d.state = old
		return err
	}
	d.cachedShare, d.loadErr, d.personalSwitch, d.returnStage = nil, nil, false, ""
	return nil
}

// ClearLocalState discards grant metadata and queued credentials after a local restore.
func (d *Daemon) ClearLocalState() (err error) {
	d.serial(func() { err = d.clearState() })
	return err
}

// SetPausedCloud atomically updates the persisted local cloud-pause flag on the actor.
func (d *Daemon) SetPausedCloud(paused bool) (err error) {
	d.serial(func() {
		d.state.PausedCloud = paused
		err = d.saveLocalStateLocked()
	})
	return err
}

// RestoreLocalForExpected runs inside the actor so a concurrent Mode B lease push can never
// race between state inspection and disk cleanup. Refuses to wipe an active/returning Mode B lease.
func (d *Daemon) RestoreLocalForExpected(expectedGrantID string, markPaused bool) (restored bool, err error) {
	d.serial(func() {
		if (d.state.Mode == store.GrantLease && d.state.GrantID != "") || d.pendingUpload != nil || d.offlinePark != nil {
			err = errors.New("当前存在未归还的独占租约，拒绝直接清理")
			return
		}
		if expectedGrantID != "" && d.state.GrantID != "" && d.state.GrantID != expectedGrantID {
			err = errors.New("当前授权已发生变化，请重试")
			return
		}
		restored, err = d.guardedCleanup(expectedGrantID)
		if err != nil {
			return
		}
		if err = d.clearPending(); err != nil {
			return
		}
		if err = d.clearOfflinePark(); err != nil {
			return
		}
		seq := d.state.DeviceSeq
		d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused}
		d.cachedShare, d.loadErr, d.personalSwitch, d.returnStage = nil, nil, false, ""
		err = d.saveLocalStateLocked()
	})
	return restored, err
}

// ClearShareForPersonalSwitch atomically verifies no Mode B lease arrived concurrently,
// clears Mode A share state, and optionally persists PausedCloud when offline.
func (d *Daemon) ClearShareForPersonalSwitch(markPaused bool) (err error) {
	d.serial(func() {
		if (d.state.Mode == store.GrantLease && d.state.GrantID != "") || d.pendingUpload != nil || d.offlinePark != nil {
			err = errors.New("检测到新的独占租约到达，请先归还后再切换至本机账号")
			return
		}
		if err = d.clearPending(); err != nil {
			return
		}
		if err = d.clearOfflinePark(); err != nil {
			return
		}
		seq := d.state.DeviceSeq
		d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused}
		d.cachedShare, d.loadErr, d.personalSwitch, d.returnStage = nil, nil, false, ""
		err = d.saveLocalStateLocked()
	})
	return err
}

// SwitchToPersonal atomically verifies no Mode B lease arrived concurrently, stops any
// running desktop apps, switches auth.json to the target personal slot, and relaunches them.
func (d *Daemon) SwitchToPersonal(ps *PersonalStash, w *CodexWriter, slotID string, markPaused bool) (meta PersonalSlotMeta, err error) {
	d.serial(func() {
		if (d.state.Mode == store.GrantLease && d.state.GrantID != "") || d.pendingUpload != nil || d.offlinePark != nil {
			err = errors.New("检测到新的独占租约到达，请先归还后再切换至本机账号")
			return
		}
		err = d.desktopRun(false, func() error {
			if err := d.clearPending(); err != nil {
				return err
			}
			if err := d.clearOfflinePark(); err != nil {
				return err
			}
			seq := d.state.DeviceSeq
			d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused}
			d.cachedShare, d.loadErr, d.personalSwitch, d.returnStage = nil, nil, false, ""
			if err := d.saveLocalStateLocked(); err != nil {
				return err
			}
			m, err := ps.SwitchToPersonalSlot(w, slotID, d.state, false)
			if err != nil {
				return err
			}
			meta = m
			return nil
		})
	})
	return meta, err
}

// serial runs a disk/state operation to completion. Network I/O is always
// outside the operation, including while the daemon is stopped.
func (d *Daemon) serial(op func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	op()
}

func (d *Daemon) stateCopy() LocalState {
	st := d.state
	if st.Cleanup != nil {
		cp := *st.Cleanup
		cp.Homes = maps.Clone(cp.Homes)
		st.Cleanup = &cp
	}
	return st
}
func (d *Daemon) CurrentState() (st LocalState) {
	d.serial(func() { st = d.stateCopy() })
	return st
}

// LocalRuntimeInfo returns non-sensitive runtime flags synchronized through the actor.
func (d *Daemon) LocalRuntimeInfo() (st LocalState, hasPending, personalSwitch bool, returnStage string) {
	d.serial(func() {
		st = d.stateCopy()
		hasPending = d.pendingUpload != nil || d.offlinePark != nil
		personalSwitch = d.personalSwitch
		returnStage = d.returnStage
	})
	return st, hasPending, personalSwitch, returnStage
}

func (d *Daemon) performOfflineWipeLocked(reason string, immediateRestart bool) error {
	st := d.state
	if st.Cleanup != nil && !st.Cleanup.Offline {
		return errors.New("清理尚未完成，请重试")
	}
	if st.GrantID == "" || st.OfflineWiped || st.ReturnWiped {
		return nil
	}
	switch st.Mode {
	case store.GrantShare:
		d.cachedShare = nil
		var restored bool
		err := d.desktopRunWithInterrupt(immediateRestart, immediateRestart, func() error {
			var wErr error
			restored, wErr = d.cleanHomes(st.GrantID, true)
			return wErr
		})
		if err != nil {
			log.Printf("失联暂清 Mode A 凭据失败: %s", localError(err))
			return err
		}
		d.state.OfflineWiped = true
		d.state.Cleanup = nil
		d.state.RestoredBackup = restored
		if err := d.saveLocalStateLocked(); err != nil {
			return err
		}
		d.emit(DaemonEvent{Kind: "offline_wiped", Detail: reason})
		return nil

	case store.GrantLease:
		// Never delete Mode B auth.json before durably parking its latest verified RT
		// into offline-park.json (0600, atomic fsync). Stop desktop apps first to avoid
		// concurrent RT rotation between read and wipe.
		var park OfflinePark
		var restored bool
		err := d.desktopRunWithInterrupt(immediateRestart, immediateRestart, func() error {
			var upload hub.AgentMessage
			err := errors.New("缺少有效的离线暂存凭据")
			if !d.hasPark() || d.liveLeaseNewer() {
				upload, err = d.readLease()
			}
			if err != nil {
				// Nothing readable is newer than the park or the queue. What is
				// signed in now is judged again before anything is replaced.
				parked, e := d.parkQueued()
				if e != nil || !parked {
					return errors.Join(err, e)
				}
				park = *d.offlinePark
			} else {
				gen := st.Generation
				if hashToken(upload.RefreshToken) != st.LastRTHash {
					gen++
				}
				park = OfflinePark{
					GrantID:          st.GrantID,
					AccountID:        st.AccountID,
					Generation:       gen,
					ChatGPTAccountID: upload.ChatGPTAccountID,
					ChatGPTUserID:    upload.ChatGPTUserID,
					ATExpiresAt:      upload.ATExpiresAt,
					ParkedAt:         d.now().UTC().Format(time.RFC3339),
					Tokens: CodexAuthTokens{
						IDToken:      upload.IDToken,
						AccessToken:  upload.AccessToken,
						RefreshToken: upload.RefreshToken,
						AccountID:    upload.ChatGPTAccountID,
					},
				}
				raw, err := json.MarshalIndent(park, "", "  ")
				if err != nil {
					return err
				}
				if err := atomicWriteFile(d.offlineParkPath(), append(raw, '\n'), 0600); err != nil {
					return fmt.Errorf("写入 offline-park.json 失败: %w", err)
				}
				d.offlinePark = &park
			}
			var wErr error
			restored, wErr = d.cleanHomes(st.GrantID, true)
			return wErr
		})
		if err != nil {
			log.Printf("失联暂存并清理 Mode B 凭据失败: %s", localError(err))
			return err
		}
		d.state.Generation = park.Generation
		d.state.LastRTHash = hashToken(park.Tokens.RefreshToken)
		if park.ATExpiresAt != "" {
			d.state.ATExpiresAt = park.ATExpiresAt
		}
		d.state.OfflineWiped = true
		d.state.Cleanup = nil
		d.state.RestoredBackup = restored
		if err := d.saveLocalStateLocked(); err != nil {
			return err
		}
		d.emit(DaemonEvent{Kind: "offline_wiped", Detail: reason})
		return nil
	}
	return nil
}

// loginDevice signs in to POST /agent/v1/login with a user name and a password.
func loginDevice(ctx context.Context, serverURL string, hc *http.Client, username, password, name string, codexHomes []string) (computerLogin, error) {
	return postComputer(ctx, serverURL, hc, "/agent/v1/login", describeComputer(username, password, name, codexHomes))
}

func describeComputer(username, password, name string, codexHomes []string) map[string]any {
	hostname, _ := os.Hostname()
	if strings.TrimSpace(name) == "" {
		name = hostname
	}
	return map[string]any{
		"username": strings.TrimSpace(username),
		"password": password,
		"name":     strings.TrimSpace(name),
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"hostname": hostname,
		"appInfo":  DetectAppInfo(codexHomes),
	}
}

func postComputer(ctx context.Context, serverURL string, hc *http.Client, path string, payload map[string]any) (out computerLogin, err error) {
	for solved := false; ; solved = true {
		raw, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+path, bytes.NewReader(raw))
		if err != nil {
			return out, err
		}
		req.Header.Set("Content-Type", "application/json")
		announce(req)
		res, err := hc.Do(req)
		if err != nil {
			return out, lostAnswer{err}
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		res.Body.Close()
		if err != nil {
			return out, lostAnswer{err}
		}
		if res.StatusCode != http.StatusOK {
			var no struct {
				Error     string `json:"error"`
				Code      string `json:"code"`
				Challenge string `json:"challenge"`
				Bits      int    `json:"bits"`
			}
			_ = json.Unmarshal(body, &no)
			if no.Code == "challenge_required" && !solved {
				if answer, ok := solvePuzzle(ctx, no.Challenge, no.Bits); ok {
					payload["challenge"], payload["answer"] = no.Challenge, answer
					continue
				}
			}
			if text := strings.TrimSpace(no.Error); text != "" {
				return out, errors.New(text)
			}
			if path != "/agent/v1/login" && res.StatusCode == http.StatusNotFound {
				return out, errors.New("服务器暂不支持在客户端注册，请到网站注册")
			}
			return out, fmt.Errorf("登录失败 (%d)", res.StatusCode)
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return out, err
		}
		if out.DeviceID == "" || out.Token == "" {
			return out, errors.New("服务端返回登录信息不完整")
		}
		return out, nil
	}
}

// Logout calls POST /agent/v1/logout to revoke this device and free its device quota slot.
func Logout(ctx context.Context, serverURL string, hc *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+"/agent/v1/logout", nil)
	if err != nil {
		return err
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusUnauthorized {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return errors.New(strings.TrimSpace(errBody.Error))
		}
		return fmt.Errorf("退出登录失败 (%d)", res.StatusCode)
	}
	return nil
}

// SwitchRemoteGrant calls POST /agent/v1/grants/switch to activate a standby Mode A grant
// or pause an active Mode A grant (when grantID == "").
func SwitchRemoteGrant(ctx context.Context, serverURL string, hc *http.Client, grantID string) (activeGrantID string, pushed bool, grants []store.DeviceGrantView, err error) {
	raw, _ := json.Marshal(map[string]string{"grantId": strings.TrimSpace(grantID)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+"/agent/v1/grants/switch", bytes.NewReader(raw))
	if err != nil {
		return "", false, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return "", false, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil {
		return "", false, nil, err
	}
	if len(body) > 2<<20 {
		return "", false, nil, errors.New("切换响应超过大小限制")
	}
	if res.StatusCode != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return "", false, nil, errors.New(strings.TrimSpace(errBody.Error))
		}
		return "", false, nil, fmt.Errorf("切换失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		ActiveGrantID string                  `json:"activeGrantId"`
		Pushed        bool                    `json:"pushed"`
		Grants        []store.DeviceGrantView `json:"grants"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", false, nil, err
	}
	if out.Grants == nil {
		out.Grants = []store.DeviceGrantView{}
	}
	return out.ActiveGrantID, out.Pushed, out.Grants, nil
}

func (d *Daemon) revoke() error {
	_, err := d.guardedCleanup("")
	if err == nil {
		err = d.clearState()
	}
	if err != nil {
		d.emit(DaemonEvent{Kind: "revoked", State: "revoked", Detail: "清理失败"})
		return fmt.Errorf("设备已被吊销，清理托管凭据失败: %w", err)
	}
	d.emit(DaemonEvent{Kind: "revoked", State: "revoked", Detail: "设备已吊销，已恢复原登录"})
	return errors.New("设备已被吊销，已清除托管凭据")
}

// All homes participate in the desktop guard, even when the primary
// marker is absent. A failed stop means the mutation never ran.
func (d *Daemon) guardedCleanup(grant string) (restored bool, err error) {
	if err = checkVolumes(d.Writer.Homes); err != nil {
		return
	}
	needed := false
	for _, h := range d.Writer.Homes {
		m, e := ReadMarker(h)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return false, e
		}
		if grant == "" || m.GrantID == grant {
			if m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || d.state.GrantID == m.GrantID && m.AccountID != d.state.AccountID {
				return false, errors.New(changedLogin)
			}
			needed = true
		}
	}
	if !needed {
		return d.cleanHomes(grant, false)
	}
	err = d.desktopRun(false, func() error {
		var e error
		restored, e = d.cleanHomes(grant, false)
		return e
	})
	return
}

func (st *LocalState) updateMetadata(msg hub.ServerMessage) {
	st.Email = firstStr(msg.Email, st.Email)
	st.PlanType = firstStr(msg.PlanType, st.PlanType)
	if msg.Type == "token_push" || msg.Type == "grant_state" {
		// A delivery cutoff may include a budget deadline. Clear any old
		// cutoff on an unbounded push. The UI resolves the term separately.
		st.EndsAt = msg.EndsAt
	} else {
		st.EndsAt = firstStr(msg.EndsAt, st.EndsAt)
	}
	ui := oauth.ExtractUserInfo(msg.IDToken, msg.AccessToken)
	st.ChatGPTAccountID = firstStr(msg.ChatGPTAccountID, ui.ChatGPTAccountID, st.ChatGPTAccountID)
	st.ChatGPTUserID = firstStr(msg.ChatGPTUserID, ui.ChatGPTUserID, st.ChatGPTUserID)
}

func (d *Daemon) applyPush(msg hub.ServerMessage) (hub.AgentMessage, error) {
	ack := hub.AgentMessage{Type: "ack", GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation, OK: true}
	if msg.GrantID == "" || msg.AccountID == "" || msg.Generation < 0 || d.state.ReturnWiped || d.state.Cleanup != nil {
		return ack, errors.New("缺少授权 ID 或本地正在归还")
	}
	// Never let a different grant (such as a late Mode A push) overwrite an unreturned Mode B lease!
	if d.state.Mode == store.GrantLease && d.state.GrantID != "" && d.state.GrantID != msg.GrantID {
		return ack, errors.New("当前独占租约尚未归还，拒绝覆盖")
	}
	// Reject stale out-of-order pushes superseded by a newer device grant sequence.
	if msg.DeviceSeq > 0 && d.state.DeviceSeq > 0 && msg.DeviceSeq < d.state.DeviceSeq {
		return ack, errors.New("忽略过期的授权推送")
	}
	// If user explicitly paused cloud Mode A offline, do not silently overwrite their personal login on reconnect.
	if d.state.PausedCloud && msg.Mode == store.GrantShare {
		return ack, errors.New("本地已暂停共享接管，保留当前本机登录")
	}
	wasOfflineWiped := d.state.OfflineWiped
	prevGrantID, prevAccountID, prevMode := d.state.GrantID, d.state.AccountID, d.state.Mode
	seq := max(msg.DeviceSeq, d.state.DeviceSeq)
	st := LocalState{
		GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Generation: msg.Generation,
		DeviceSeq: seq, ATExpiresAt: msg.ATExpiresAt, LastRTHash: hashToken(strings.TrimSpace(msg.RefreshToken)),
	}
	if d.Writer.expected == nil {
		st.ManagedHomesSHA = d.Writer.homesDigest(msg.Mode)
		if err := d.checkManagedHomes(); err != nil {
			return ack, err
		}
	}
	st.updateMetadata(msg)
	if msg.Mode == store.GrantLease && d.state.GrantID == msg.GrantID && d.state.Mode == store.GrantLease {
		// If parked offline, restore the parked lease (preserving any offline-rotated RT) instead of
		// overwriting with an older push.
		if d.state.OfflineWiped {
			d.state.updateMetadata(msg)
			if err := d.saveLocalStateLocked(); err != nil {
				return ack, err
			}
			if d.offlinePark != nil && d.offlinePark.GrantID == msg.GrantID && d.offlinePark.Generation >= msg.Generation {
				if err := d.restoreParkedLeaseLocked(msg); err != nil {
					return ack, err
				}
				ack.Generation = d.state.Generation
				return ack, nil
			}
		} else {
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
	}
	if d.pendingUpload != nil || d.state.Returning {
		return ack, errors.New("上一租约仍有未确认的上传或归还")
	}
	tokens := CodexAuthTokens{IDToken: msg.IDToken, AccessToken: msg.AccessToken, RefreshToken: msg.RefreshToken, AccountID: st.ChatGPTAccountID}
	if msg.Mode == store.GrantShare {
		tokens.RefreshToken = vault.PlaceholderRefreshToken
	}

	// Never restart desktop apps for periodic same-account Mode A AT refresh (same GrantID + AccountID + Mode,
	// not recovering from offline wipe, and primary home already managed by this grant).
	sameIdentity := !wasOfflineWiped && prevGrantID == msg.GrantID && prevAccountID == msg.AccountID && prevMode == msg.Mode && prevGrantID != ""
	if sameIdentity {
		if m, err := d.Writer.ReadPrimaryMarker(); err != nil || m.ManagedBy != managedBy || m.GrantID != msg.GrantID || m.Phase != phaseManaged {
			sameIdentity = false
		}
	}

	if prevMode == store.GrantShare && !wasOfflineWiped && msg.Mode == store.GrantLease {
		for _, home := range d.Writer.Homes[1:] {
			m, e := ReadMarker(home)
			if e != nil || m.GrantID != prevGrantID || m.AccountID != prevAccountID {
				return ack, errors.New(changedLogin)
			}
		}
	}
	var writeErr error
	if sameIdentity {
		d.preservePersonalLocked()
		if d.Writer.holds(st, tokens) {
			// Every new connection brings the same login again. Leave the file alone
			// that Codex reads, only the terms may have changed.
			d.state = st
			writeErr = d.saveLocalStateLocked()
		} else {
			writeErr = d.Writer.applyPush(st, tokens, true)
		}
	} else {
		writeErr = d.desktopRun(false, func() error {
			// Desktop apps are stopped here, so the personal login cannot rotate between save and overwrite.
			d.preservePersonalLocked()
			return d.Writer.applyPush(st, tokens, true)
		})
	}
	if writeErr != nil {
		return ack, writeErr
	}
	_ = d.clearOfflinePark()
	d.state, d.cachedShare, d.personalSwitch, d.returnStage = st, nil, false, ""
	if msg.Mode == store.GrantShare {
		d.cachedShare = &tokens
	}
	d.stateDirty = false
	if d.Writer.expected != nil {
		if err := d.saveLocalStateLocked(); err != nil {
			return ack, err
		}
	}
	if wasOfflineWiped {
		d.emit(DaemonEvent{Kind: "grant", Detail: "已重连并恢复托管登录"})
	} else {
		d.emit(DaemonEvent{Kind: "grant", Detail: "已同步托管登录"})
	}
	return ack, nil
}

// preservePersonalLocked runs on the actor right before a managed write. It never holds
// codexWriteMu across ApplyManagedAuth: the stash scan releases it before the write starts.
// Managed, pending, or parked credentials are never captured.
func (d *Daemon) preservePersonalLocked() {
	if d.PersonalStash == nil {
		return
	}
	hasPending := d.pendingUpload != nil || d.offlinePark != nil
	sync, err := d.PersonalStash.SyncAndList(d.Writer, d.state, hasPending)
	if err != nil {
		log.Printf("自动保存本机账号失败: %s", localError(err))
		return
	}
	for range sync.Added {
		d.emit(DaemonEvent{Kind: "personal_detected", Detail: personalDetectedDetail})
	}
}

func (d *Daemon) restoreParkedLeaseLocked(msg hub.ServerMessage) error {
	park := d.offlinePark
	if park == nil || park.GrantID != d.state.GrantID || park.AccountID != d.state.AccountID ||
		strings.TrimSpace(park.Tokens.RefreshToken) == "" {
		return errors.New("缺少与当前租约匹配的 offline-park.json，无法恢复")
	}
	err := d.desktopRun(false, func() error {
		d.preservePersonalLocked()
		return d.Writer.ApplyManagedAuth(park.GrantID, park.AccountID, store.GrantLease, park.Generation, park.Tokens)
	})
	if err != nil {
		return err
	}
	if err := d.clearOfflinePark(); err != nil {
		return err
	}
	d.state.OfflineWiped = false
	d.state.RestoredBackup = false
	d.state.Generation = park.Generation
	d.state.LastRTHash = hashToken(park.Tokens.RefreshToken)
	if park.ATExpiresAt != "" {
		d.state.ATExpiresAt = park.ATExpiresAt
	}
	if err := d.saveLocalStateLocked(); err != nil {
		return err
	}
	d.emit(DaemonEvent{Kind: "grant", Detail: "已重连并恢复托管登录"})
	return nil
}

func (d *Daemon) scanLeaseFromPark(request string) (*hub.AgentMessage, error) {
	park := d.offlinePark
	if park == nil || park.GrantID != d.state.GrantID || park.AccountID != d.state.AccountID ||
		strings.TrimSpace(park.Tokens.RefreshToken) == "" {
		return nil, errors.New("缺少有效的离线暂存凭据")
	}
	st := d.state
	if park.Generation > st.Generation {
		st.Generation = park.Generation
	}
	hash := hashToken(park.Tokens.RefreshToken)
	if hash != st.LastRTHash {
		if park.Generation <= d.state.Generation {
			st.Generation++
		}
		st.LastRTHash = hash
		st.ReturnUploadedGen = 0
	} else if request == "" {
		return nil, nil
	}
	st.Returning = st.Returning || request == "return_upload"
	if park.ATExpiresAt != "" {
		st.ATExpiresAt = park.ATExpiresAt
	}
	upload := hub.AgentMessage{
		Type:             "rt_upload",
		GrantID:          st.GrantID,
		AccountID:        st.AccountID,
		Generation:       st.Generation,
		IDToken:          park.Tokens.IDToken,
		AccessToken:      park.Tokens.AccessToken,
		RefreshToken:     strings.TrimSpace(park.Tokens.RefreshToken),
		ChatGPTAccountID: firstStr(park.ChatGPTAccountID, park.Tokens.AccountID, st.ChatGPTAccountID),
		ChatGPTUserID:    firstStr(park.ChatGPTUserID, st.ChatGPTUserID),
		ATExpiresAt:      st.ATExpiresAt,
	}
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
	live, err := d.Writer.readAuthForMarker(*m)
	if err != nil {
		return hub.AgentMessage{}, err
	}
	t := live.Tokens
	rt := strings.TrimSpace(t.RefreshToken)
	if rt == "" || rt == vault.PlaceholderRefreshToken {
		return hub.AgentMessage{}, errors.New("缺少有效的托管刷新令牌，拒绝上传")
	}
	// The file can change after verifyFiles. Recheck the tokens we actually
	// read before the queue can make a different login look like a rotation.
	if live.OpenAIAPIKey != nil && *live.OpenAIAPIKey != "" ||
		hashToken(rt) != st.LastRTHash && (m.Generation != st.Generation || m.RefreshSHA256 != st.LastRTHash ||
			t.AccessToken == "" || hashToken(t.AccessToken) != m.AccessSHA256) {
		return hub.AgentMessage{}, errors.New(changedLogin)
	}
	ui := oauth.ExtractUserInfo(t.IDToken, t.AccessToken)
	account := firstStr(strings.TrimSpace(t.AccountID), ui.ChatGPTAccountID)
	// The auth.json field must not mask a conflicting identity inside a JWT.
	conflict := func(id oauth.UserInfo) bool {
		return (id.ChatGPTAccountID != "" && id.ChatGPTAccountID != account) ||
			(st.ChatGPTUserID != "" && id.ChatGPTUserID != "" && id.ChatGPTUserID != st.ChatGPTUserID)
	}
	if (m.ChatGPTUserID == "" || ui.ChatGPTUserID == "" || ui.ChatGPTUserID != m.ChatGPTUserID || account == "" || m.ChatGPTAccountID == "" || m.AccountID != st.AccountID || m.Mode != "lease" || m.Generation > st.Generation) ||
		(st.ChatGPTAccountID != "" && account != st.ChatGPTAccountID) ||
		(m.ChatGPTAccountID != "" && account != m.ChatGPTAccountID) ||
		conflict(ui) || (t.IDToken != "" && conflict(oauth.ExtractUserInfo("", t.AccessToken))) {
		if !d.personalSwitch {
			d.personalSwitch = true
			d.emit(DaemonEvent{Kind: "personal_switch", Detail: "检测到账号已切换，已暂停同步，保留当前登录"})
		}
		return hub.AgentMessage{}, errors.New("Codex 可能已切换至个人或其他账号，账号或用户身份不匹配，拒绝上传")
	}
	if d.personalSwitch {
		d.personalSwitch = false
		d.emit(DaemonEvent{Kind: "grant", Detail: "已恢复同步"})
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
	// Only promote a new fingerprint after the queue and matching
	// generation are durable. Never bless a second, intervening disk edit.
	if err := d.pinRotation(upload); err != nil {
		return nil, err
	}
	return &upload, nil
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

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func (d *Daemon) pinRotation(upload hub.AgentMessage) error {
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	m, err := d.Writer.ReadPrimaryMarker()
	if err != nil {
		return err
	}
	raw, err := readRegularFile(filepath.Join(d.Writer.PrimaryHome(), "auth.json"))
	if err != nil {
		return err
	}
	var doc CodexAuthFile
	if m.Phase != phaseManaged || m.Mode != "lease" || m.GrantID != upload.GrantID || m.AccountID != upload.AccountID || m.Generation > upload.Generation || json.Unmarshal(raw, &doc) != nil || doc.Tokens.RefreshToken != upload.RefreshToken || doc.Tokens.AccessToken != upload.AccessToken || doc.Tokens.IDToken != upload.IDToken {
		return errors.New(changedLogin)
	}
	if fileSHA256(raw) == m.AuthSHA256 {
		return nil
	}
	if !m.matchesLease(raw) {
		return errors.New(changedLogin)
	}
	m.Generation = upload.Generation
	m.AuthSHA256 = fileSHA256(raw)
	m.AccessSHA256 = hashToken(upload.AccessToken)
	m.RefreshSHA256 = hashToken(upload.RefreshToken)
	return m.write(d.Writer.PrimaryHome(), phaseManaged)
}

var errAccessDenied = errors.New("网关拒绝访问，请检查设备身份和接入权限")

var errTLSConfig = errors.New("服务端证书验证失败，请检查 -server 地址、系统时间和 -ca 证书")

func tlsConfigError(err error) error {
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) {
		return errTLSConfig
	}
	return nil
}
