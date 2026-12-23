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
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// PendingWipeAck records only the result of local cleanup. It cannot
// contain an upload payload, a token or a copy of the original login.
type PendingWipeAck struct {
	DeviceID       string          `json:"deviceId,omitempty"`
	Server         string          `json:"server,omitempty"`
	Previous       *PendingWipeAck `json:"previous,omitempty"`
	Type           string          `json:"type"`
	GrantID        string          `json:"grantId"`
	AccountID      string          `json:"accountId"`
	Generation     int64           `json:"generation"`
	RestoredBackup bool            `json:"restoredBackup"`
}

// LocalState contains only grant metadata. Token material is confined to auth.json
// and the private, short-lived pending upload file.
type LocalState struct {
	ManagedHomesSHA   string            `json:"managedHomesSha,omitempty"`
	WipeHistory       *[]PendingWipeAck `json:"wipeHistory,omitempty"`
	Cleanup           *cleanupPlan      `json:"cleanup,omitempty"`
	PendingWipeAck    *PendingWipeAck   `json:"pendingWipeAck,omitempty"`
	GrantID           string            `json:"grantId"`
	AccountID         string            `json:"accountId"`
	Mode              string            `json:"mode"` // share | lease
	Generation        int64             `json:"generation"`
	DeviceSeq         int64             `json:"deviceSeq,omitempty"`
	Email             string            `json:"email"`
	PlanType          string            `json:"planType"`
	ATExpiresAt       string            `json:"atExpiresAt"`
	EndsAt            string            `json:"endsAt"`
	LastRTHash        string            `json:"lastRtHash"`
	ChatGPTAccountID  string            `json:"chatgptAccountId"`
	ChatGPTUserID     string            `json:"chatgptUserId"`
	PausedCloud       bool              `json:"pausedCloud,omitempty"`
	OfflineWiped      bool              `json:"offlineWiped,omitempty"`
	LastContactAt     string            `json:"lastContactAt,omitempty"`
	Returning         bool              `json:"returning,omitempty"`
	ReturnUploadedGen int64             `json:"returnUploadedGen,omitempty"`
	ReturnWiped       bool              `json:"returnWiped,omitempty"`
	RestoredBackup    bool              `json:"restoredBackup,omitempty"`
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

// Daemon runs the resident WebSocket sync loop (mTLS or Bearer token) and the offline lease watcher.
type Daemon struct {
	ServerURL        string
	HTTPClient       *http.Client
	BearerToken      string
	StateDir         string
	Writer           *CodexWriter
	Desktop          *DesktopManager
	WatchPeriod      time.Duration
	PullCheckSec     time.Duration
	HeartbeatSec     time.Duration
	HeartbeatTimeout time.Duration
	OfflineWipeAfter time.Duration
	WakeGracePeriod  time.Duration
	Now              func() time.Time
	OnEvent          func(DaemonEvent)
	// PersonalStash, when set, automatically saves any unmanaged live personal login
	// into personal-stash.json right before a managed push overwrites auth.json.
	PersonalStash *PersonalStash

	// mu protects actor startup/shutdown and serializes standalone CLI operations.
	// While Run is active only the actor touches the fields below opCh.
	mu              sync.Mutex
	pullV2          chan struct{}
	opCh            chan func()
	state           LocalState
	cachedShare     *CodexAuthTokens
	pendingUpload   *hub.AgentMessage
	offlinePark     *OfflinePark
	loadErr         error
	stateDirty      bool
	enqueue         func(hub.AgentMessage)
	connected       bool
	connectedDevice string
	// Set by an explicit local restore: keep a login that cannot be told apart
	// from the lease, and confirm nothing to the server about it.
	keepLogin            bool
	cancelConn           func(error)
	lastContact          time.Time
	lastPersistedContact time.Time
	lastTickWall         time.Time
	wakeGraceUntil       time.Time
	httpReturning        bool
	personalSwitch       bool
	returnStage          string
}

func NewDaemon(serverURL string, hc *http.Client, stateDir string, codexHomes []string) *Daemon {
	d := &Daemon{
		ServerURL:        strings.TrimSuffix(serverURL, "/"),
		HTTPClient:       hc,
		StateDir:         stateDir,
		Writer:           NewCodexWriter(codexHomes, stateDir),
		Desktop:          NewDesktopManager(nil),
		WatchPeriod:      2 * time.Second,
		PullCheckSec:     30 * time.Second,
		HeartbeatSec:     15 * time.Second,
		HeartbeatTimeout: 8 * time.Second,
		OfflineWipeAfter: 2 * time.Minute,
		WakeGracePeriod:  15 * time.Second,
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

func (d *Daemon) offlineWipeAfter() time.Duration {
	if d.OfflineWipeAfter > 0 {
		return d.OfflineWipeAfter
	}
	return 2 * time.Minute
}

func (d *Daemon) heartbeatTimeout() time.Duration {
	if d.HeartbeatTimeout > 0 {
		return d.HeartbeatTimeout
	}
	return 8 * time.Second
}

func (d *Daemon) wakeGracePeriod() time.Duration {
	if d.WakeGracePeriod > 0 {
		return d.WakeGracePeriod
	}
	return 15 * time.Second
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
		if d.state.LastContactAt != "" {
			if t, err := time.Parse(time.RFC3339, d.state.LastContactAt); err == nil {
				d.lastContact = t
				d.lastPersistedContact = t
			}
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

func (d *Daemon) clearState() error { return d.clearWithReceipt(nil) }
func (d *Daemon) clearWithReceipt(receipt *PendingWipeAck) error {
	if err := d.clearPending(); err != nil {
		return err
	}
	if err := d.clearOfflinePark(); err != nil {
		return err
	}
	old := d.state
	if receipt != nil {
		if receipt.Server == "" {
			receipt.Server = d.ServerURL
		}
		if receipt.DeviceID == "" {
			receipt.DeviceID = d.connectedDevice
		}
		receipt.Previous = old.PendingWipeAck
		trimReceipts(receipt)
	} else {
		receipt = old.PendingWipeAck
	}
	d.state = LocalState{PendingWipeAck: receipt, WipeHistory: old.WipeHistory}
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
		d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused, PendingWipeAck: d.state.PendingWipeAck, WipeHistory: d.state.WipeHistory}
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
		d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused, PendingWipeAck: d.state.PendingWipeAck, WipeHistory: d.state.WipeHistory}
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
			d.state = LocalState{DeviceSeq: seq, PausedCloud: markPaused, PendingWipeAck: d.state.PendingWipeAck, WipeHistory: d.state.WipeHistory}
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

// PrepareShutdown temporarily clears managed credentials on normal client exit:
// Mode A clears auth.json; Mode B atomically fsyncs latest credentials (including
// any offline-rotated RT) into offline-park.json before clearing auth.json.
// Next launch reconnects and automatically restores if the grant is still valid.
func (d *Daemon) PrepareShutdown() (err error) {
	d.serial(func() {
		d.flushContactLocked()
		if d.state.GrantID != "" && !d.state.OfflineWiped && !d.state.ReturnWiped && !d.httpReturning && !d.personalSwitch {
			err = d.performOfflineWipeLocked("应用退出，已暂清托管登录", true)
		}
	})
	if d.Desktop != nil {
		err = errors.Join(err, d.Desktop.Flush())
	}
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

func (d *Daemon) stateCopy() LocalState {
	st := d.state
	if st.WipeHistory != nil {
		cp := slices.Clone(*st.WipeHistory)
		st.WipeHistory = &cp
	}
	if st.Cleanup != nil {
		cp := *st.Cleanup
		if cp.Receipt != nil {
			r := *cp.Receipt
			cp.Receipt = &r
		}
		cp.Homes = maps.Clone(cp.Homes)
		st.Cleanup = &cp
	}
	if st.PendingWipeAck != nil {
		dest := &st.PendingWipeAck
		for src := d.state.PendingWipeAck; src != nil; src = src.Previous {
			cp := *src
			*dest = &cp
			dest = &cp.Previous
		}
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

// TriggerPullNow requests an immediate Mode A refresh or Mode B lease rotation upload over the active stream.
func (d *Daemon) TriggerPullNow() (sent bool) {
	d.serial(func() {
		if d.enqueue == nil || d.state.GrantID == "" {
			return
		}
		if d.state.Mode == store.GrantShare {
			d.enqueue(hub.AgentMessage{
				Type:       "pull_request",
				GrantID:    d.state.GrantID,
				AccountID:  d.state.AccountID,
				Generation: d.state.Generation,
				Reason:     "手动刷新",
			})
			sent = true
			return
		}
		if d.state.Mode == store.GrantLease && d.state.Cleanup == nil && !d.httpReturning && !d.state.ReturnWiped && !d.state.OfflineWiped {
			upload, err := d.scanLease("rt_upload")
			if err == nil && upload != nil {
				d.enqueue(*upload)
				sent = true
			}
		}
	})
	return sent
}

func (d *Daemon) markContactLocked(now time.Time) {
	d.lastContact = now
	d.wakeGraceUntil = time.Time{}
	if d.state.GrantID == "" {
		return
	}
	if d.lastPersistedContact.IsZero() || now.Round(0).Sub(d.lastPersistedContact.Round(0)) >= 30*time.Second {
		d.state.LastContactAt = now.UTC().Format(time.RFC3339)
		if err := d.saveLocalStateLocked(); err == nil {
			d.lastPersistedContact = now
		}
	}
}

func (d *Daemon) flushContactLocked() {
	if d.state.GrantID == "" || d.lastContact.IsZero() {
		return
	}
	ts := d.lastContact.UTC().Format(time.RFC3339)
	if d.state.LastContactAt != ts {
		d.state.LastContactAt = ts
		if err := d.saveLocalStateLocked(); err == nil {
			d.lastPersistedContact = d.lastContact
		}
	}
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
			restored, wErr = d.cleanHomes(st.GrantID, true, nil)
			return wErr
		})
		if err != nil {
			log.Printf("失联暂清 Mode A 凭据失败: %v", err)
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
			restored, wErr = d.cleanHomes(st.GrantID, true, nil)
			return wErr
		})
		if err != nil {
			log.Printf("失联暂存并清理 Mode B 凭据失败: %v", err)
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

func (d *Daemon) checkOfflineTimeoutLocked(now time.Time) {
	if d.connected || d.state.GrantID == "" || d.state.OfflineWiped || d.state.ReturnWiped || d.httpReturning || d.personalSwitch {
		return
	}
	if !d.wakeGraceUntil.IsZero() && now.Before(d.wakeGraceUntil) {
		return
	}
	if d.lastContact.IsZero() {
		d.lastContact = now
		return
	}
	offlineFor := now.Round(0).Sub(d.lastContact.Round(0))
	if offlineFor < d.offlineWipeAfter() {
		return
	}
	_ = d.performOfflineWipeLocked("失联超时，已暂清托管登录", false)
}

// The watcher stays alive across dial attempts, backoff and connection teardown.
func (d *Daemon) runOps(ops <-chan func(), done chan<- struct{}) {
	defer close(done)
	now := d.now()
	d.lastTickWall = now
	if d.state.GrantID != "" && !d.state.OfflineWiped {
		if d.lastContact.IsZero() {
			d.lastContact = now
		} else if now.Round(0).Sub(d.lastContact.Round(0)) >= d.offlineWipeAfter() {
			// Process started (or host woke) after already exceeding the offline grace window:
			// allow a reconnect buffer before clearing managed credentials.
			d.wakeGraceUntil = now.Add(d.wakeGracePeriod())
		}
	}
	ticker := time.NewTicker(d.WatchPeriod)
	defer ticker.Stop()
	d.checkModeBRotation()
	d.checkOfflineTimeoutLocked(now)
	for {
		select {
		case op, ok := <-ops:
			if !ok {
				return
			}
			op()
		case <-ticker.C:
			tickNow := d.now()
			// Strip monotonic clock with Round(0) so macOS sleep/wake wall jumps are detected.
			wallJump := tickNow.Round(0).Sub(d.lastTickWall.Round(0))
			jumpThreshold := max(15*time.Second, d.WatchPeriod*3)
			if !d.lastTickWall.IsZero() && wallJump > jumpThreshold {
				grace := tickNow.Add(d.wakeGracePeriod())
				if grace.After(d.wakeGraceUntil) {
					d.wakeGraceUntil = grace
				}
				if d.cancelConn != nil {
					d.cancelConn(errors.New("检测到系统休眠唤醒，重新建连"))
				}
			}
			d.lastTickWall = tickNow
			d.checkModeBRotation()
			d.checkOfflineTimeoutLocked(tickNow)
		}
	}
}

// Enroll registers this device using a one-time enrollment code and pins its client certificate.
func Enroll(ctx context.Context, serverURL string, hc *http.Client, code, name string, codexHomes []string) (deviceID, tenantName string, err error) {
	return enrollDevice(ctx, serverURL, hc, code, name, codexHomes, nil)
}
func enrollDevice(ctx context.Context, serverURL string, hc *http.Client, code, name string, codexHomes []string, tenantID *string) (deviceID, tenantName string, err error) {
	return registerDevice(ctx, serverURL, hc, code, name, codexHomes, tenantID, tenantID != nil)
}
func registerDevice(ctx context.Context, serverURL string, hc *http.Client, code, name string, codexHomes []string, tenantID *string, v2 bool) (deviceID, tenantName string, err error) {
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
	announceBuild(req)
	if v2 {
		req.Header.Set("X-Accts-Protocol", "2")
	}
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	res, err := hc.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		if standardTransport(hc) && !connected.Load() {
			return "", "", errors.Join(errNotRegistered, err)
		}
		return "", "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK {
		err := fmt.Errorf("注册失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
		if !v2 && (res.StatusCode == 400 || res.StatusCode == 403 || res.StatusCode == 422) {
			err = errors.Join(errNotRegistered, err)
		}
		return "", "", err
	}
	var out struct {
		TenantID   string `json:"tenantId"`
		DeviceID   string `json:"deviceId"`
		TenantName string `json:"tenantName"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", err
	}
	if tenantID != nil {
		*tenantID = out.TenantID
	}
	return out.DeviceID, out.TenantName, nil
}

// FetchRemoteState calls GET /agent/v1/state.
func FetchRemoteState(ctx context.Context, serverURL string, hc *http.Client) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/agent/v1/state", nil)
	if err != nil {
		return nil, err
	}
	announce(req)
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

// Login authenticates with username + password via POST /agent/v1/login and returns a revocable device token.
func Login(ctx context.Context, serverURL string, hc *http.Client, username, password, name string, codexHomes []string) (deviceID, tenantName, token string, err error) {
	return loginDevice(ctx, serverURL, hc, username, password, name, codexHomes, nil)
}
func loginDevice(ctx context.Context, serverURL string, hc *http.Client, username, password, name string, codexHomes []string, tenantID *string) (deviceID, tenantName, token string, err error) {
	hostname, _ := os.Hostname()
	if strings.TrimSpace(name) == "" {
		name = hostname
	}
	payload := map[string]any{
		"username": strings.TrimSpace(username),
		"password": password,
		"name":     strings.TrimSpace(name),
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"hostname": hostname,
		"appInfo":  DetectAppInfo(codexHomes),
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+"/agent/v1/login", bytes.NewReader(raw))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if tenantID != nil {
		req.Header.Set("X-Accts-Protocol", "2")
		announce(req)
	} else {
		announceBuild(req)
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return "", "", "", errors.New(strings.TrimSpace(errBody.Error))
		}
		return "", "", "", fmt.Errorf("登录失败 (%d)", res.StatusCode)
	}
	var out struct {
		TenantID   string `json:"tenantId"`
		DeviceID   string `json:"deviceId"`
		TenantName string `json:"tenantName"`
		Token      string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", "", err
	}
	if out.DeviceID == "" || out.Token == "" {
		return "", "", "", errors.New("服务端返回登录信息不完整")
	}
	if tenantID != nil {
		*tenantID = out.TenantID
	}
	return out.DeviceID, out.TenantName, out.Token, nil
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

// FetchRemoteGrants calls GET /agent/v1/state and decodes the open cloud grants assigned to this device.
func FetchRemoteGrants(ctx context.Context, serverURL string, hc *http.Client) ([]store.DeviceGrantView, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/agent/v1/state", nil)
	if err != nil {
		return nil, err
	}
	announce(req)
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > 2<<20 {
		return nil, errors.New("服务端授权列表超过大小限制")
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("查询授权列表失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Grants []store.DeviceGrantView `json:"grants"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if out.Grants == nil {
		out.Grants = []store.DeviceGrantView{}
	}
	return out.Grants, nil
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
	if err := d.recoverPush(); err != nil {
		d.mu.Unlock()
		return err
	}
	if err := d.resumeCleanup(); err != nil {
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
		d.emit(DaemonEvent{Kind: "connection", State: "connecting"})
		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		req := &http.Request{Header: http.Header{}}
		announceBuild(req)
		if d.BearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+d.BearerToken)
		}
		dialOpts := &websocket.DialOptions{HTTPClient: d.HTTPClient, HTTPHeader: req.Header}
		conn, res, err := websocket.Dial(dialCtx, d.ServerURL+"/agent/v1/stream", dialOpts)
		cancel()
		var status int
		if err == nil {
			backoff = time.Second
			d.emit(DaemonEvent{Kind: "connection", State: "online"})
			var terminal bool
			terminal, err = d.serveConnection(ctx, conn)
			if terminal {
				return err
			}
		} else if res != nil {
			status = res.StatusCode
		}
		if ctx.Err() != nil {
			d.emit(DaemonEvent{Kind: "connection", State: "disconnected"})
			return ctx.Err()
		}
		if e := tlsConfigError(err); e != nil {
			return e
		}
		switch code := websocket.CloseStatus(err); {
		case code == hub.CloseCodeReplaced:
			return errors.New("连接已被替换，自动重连已暂停")
		case status == http.StatusNotFound:
			return errors.New("未找到网关接口，请检查服务端地址和版本")
		case status == http.StatusForbidden:
			return errAccessDenied
		case status == http.StatusUpgradeRequired:
			// This program is updated by hand. Its end takes the login back.
			return errors.New("当前版本过旧，请下载新版后再运行")
		case code == hub.CloseCodeCertExpired:
			d.emit(DaemonEvent{Kind: "cert_expired", State: "cert_expired", Detail: "证书已过期"})
			return certExpiredError()
		case code == hub.CloseCodeDeviceRevoked || status == http.StatusUnauthorized:
			if terminal := d.confirmRevocation(ctx); terminal != nil {
				return terminal
			}
		}
		d.emit(DaemonEvent{Kind: "connection", State: "reconnecting", Detail: oauth.SanitizeError(err)})
		log.Printf("level=WARN 连接服务端中断 (%s)，%v 后重试", oauth.SanitizeError(err), backoff)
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
	return errors.New("设备证书已过期，无法续期。请保留原数据目录和归还待办，联系管理员核实设备后重新登记")
}

// A failed handshake or close code alone never authorizes a destructive wipe.
func (d *Daemon) confirmRevocation(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.ServerURL+"/agent/v1/state", nil)
	if err != nil {
		return err
	}
	announce(req)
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
		return errAccessDenied
	default:
		log.Printf("服务端未确认吊销 (HTTP %d)，保留本地凭据", res.StatusCode)
		return nil
	}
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

func (d *Daemon) serveConnection(ctx context.Context, conn *websocket.Conn) (terminal bool, err error) {
	conn.SetReadLimit(2 << 20)
	sctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	var hbPendingSince atomic.Int64
	defer func() {
		cancel(nil)
		conn.CloseNow()
		wg.Wait()
		d.serial(func() {
			d.connected = false
			d.connectedDevice = ""
			d.cancelConn = nil
			d.enqueue = nil
			d.flushContactLocked()
		})
	}()

	// Never let a blocked socket stall the offline watcher. Reconnect on
	// backpressure and replay the durable queue after grant reconciliation.
	// V1 handles frames in order but sends no reply to wipe_ack. Only a
	// subsequent heartbeat on this connection can confirm it passed the
	// wipe and no longer advertises the grant.
	var sent, received int
	barriers := map[*PendingWipeAck]int{}
	out := make(chan hub.AgentMessage, 32)
	enqueue := func(m hub.AgentMessage) {
		select {
		case out <- m:
			if m.Type == "heartbeat" {
				sent++
			}
			if m.Type == "wipe_ack" && m.Wiped {
				for p := d.state.PendingWipeAck; p != nil; p = p.Previous {
					if p.boundTo(d) && p.Type == m.Type && p.GrantID == m.GrantID && p.Generation == m.Generation {
						if _, ok := barriers[p]; !ok {
							barriers[p] = sent + 1
						}
						break
					}
				}
			}
		case <-sctx.Done():
		default:
			cancel(errors.New("发送队列已满"))
		}
	}
	d.serial(func() {
		d.connected = true
		d.cancelConn = cancel
		d.enqueue = enqueue
		for p := d.state.PendingWipeAck; p != nil; p = p.Previous {
			if p.boundTo(d) {
				enqueue(p.reply())
			}
		}
		d.markContactLocked(d.now())
	})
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
				if m.Type == "heartbeat" {
					hbPendingSince.CompareAndSwap(0, d.now().UnixNano())
				}
			}
		}
	})
	wg.Go(func() {
		hb := time.NewTicker(d.HeartbeatSec)
		pull := time.NewTicker(d.PullCheckSec)
		hbTimeout := d.heartbeatTimeout()
		checkInterval := min(500*time.Millisecond, max(10*time.Millisecond, hbTimeout/4))
		watchdog := time.NewTicker(checkInterval)
		defer hb.Stop()
		defer pull.Stop()
		defer watchdog.Stop()
		heartbeat := func() {
			info := DetectAppInfo(d.Writer.Homes)
			d.serial(func() {
				st := d.state
				enqueue(hub.AgentMessage{Type: "heartbeat", GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation, AppInfo: &info})
			})
		}
		heartbeat()
		for {
			select {
			case <-sctx.Done():
				return
			case <-hb.C:
				heartbeat()
			case <-watchdog.C:
				if since := hbPendingSince.Load(); since > 0 {
					if d.now().UnixNano()-since >= hbTimeout.Nanoseconds() {
						cancel(errors.New("心跳确认超时"))
						return
					}
				}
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
		if msg.Type == "heartbeat_ack" || msg.Type == "ping" || msg.Type == "welcome" {
			hbPendingSince.Store(0)
		}
		d.serial(func() {
			if msg.Type == "heartbeat_ack" && received < sent {
				received++
				for p, n := range barriers {
					if received >= n && msg.GrantID != p.GrantID {
						d.confirmCleanup(hub.ServerMessage{Type: "wipe_confirmed", OK: true, GrantID: p.GrantID, AccountID: p.AccountID, Generation: p.Generation})
						delete(barriers, p)
					}
				}
			}
			err = d.handleMessage(msg)
		})
		if err != nil {
			return true, err
		}
	}
}

// handleMessage runs on the actor. Only an explicit revocation is terminal.
func (d *Daemon) handleMessage(msg hub.ServerMessage) error {
	d.markContactLocked(d.now())
	switch msg.Type {
	case "welcome":
		d.connectedDevice = msg.DeviceID
		for p := d.state.PendingWipeAck; p != nil; p = p.Previous {
			if p.DeviceID != "" && p.boundTo(d) && d.enqueue != nil {
				d.enqueue(p.reply())
			}
		}
		log.Printf("已连接 Control Plane (deviceId=%s)", msg.DeviceID)
		if d.state.OfflineWiped && d.state.Mode == store.GrantShare && d.state.GrantID != "" && !d.state.PausedCloud && d.enqueue != nil {
			d.enqueue(hub.AgentMessage{
				Type:       "pull_request",
				GrantID:    d.state.GrantID,
				AccountID:  d.state.AccountID,
				Generation: d.state.Generation,
				Reason:     "重连恢复托管登录",
			})
		}
	case "ping":
		// Server liveness frame; contact already recorded above.
	case "return_confirmed", "wipe_confirmed":
		d.confirmCleanup(msg)
	case "heartbeat_ack":
		d.handleHeartbeatAckLocked(msg)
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
			} else {
				d.emit(DaemonEvent{Kind: "grant", Detail: "凭据已同步"})
			}
		}
	case "wipe":
		matched := msg.GrantID == "" || d.state.GrantID == msg.GrantID
		wasOfflineWiped := d.state.OfflineWiped
		reply := d.wipe(msg)
		d.enqueue(reply)
		if reply.Wiped && matched && !wasOfflineWiped {
			d.emit(DaemonEvent{Kind: "grant", Detail: "已退出托管并恢复原登录"})
		} else if reply.Wiped && matched && wasOfflineWiped {
			d.emit(DaemonEvent{Kind: "grant", Detail: "授权已失效"})
		}
	case "grants_updated":
		d.emit(DaemonEvent{Kind: "grants_updated"})
	case "lease_return":
		d.leaseReturn(msg)
	case "return_uploaded":
		d.returnUploaded(msg)
	case "revoked":
		return d.revoke()
	}
	return nil
}

func (d *Daemon) handleHeartbeatAckLocked(msg hub.ServerMessage) {
	if d.httpReturning || d.state.GrantID == "" || d.state.Cleanup != nil {
		return
	}
	if msg.GrantID == "" {
		if d.state.Mode == store.GrantShare && !d.state.PausedCloud || d.state.Mode == store.GrantLease && d.state.OfflineWiped {
			_, err := d.guardedCleanup(d.state.GrantID)
			if err == nil {
				err = d.clearState()
			}
			if err != nil {
				d.emit(DaemonEvent{Kind: "log", Detail: "本机清理未完成，请检查冲突", Retryable: true})
				return
			}
			d.emit(DaemonEvent{Kind: "grant", Detail: "授权已失效，已恢复原登录"})
		}
		return
	}
	if d.state.OfflineWiped && d.state.Mode == store.GrantShare && msg.GrantID == d.state.GrantID && !d.state.PausedCloud && d.enqueue != nil {
		d.enqueue(hub.AgentMessage{
			Type:       "pull_request",
			GrantID:    d.state.GrantID,
			AccountID:  d.state.AccountID,
			Generation: d.state.Generation,
			Reason:     "重连恢复托管登录",
		})
	}
}

// All homes participate in the desktop guard, even when the primary
// marker is absent. A failed stop means the mutation never ran.
func (d *Daemon) guardedCleanup(grant string) (bool, error) {
	return d.cleanupWithReceipt(grant, nil)
}
func (d *Daemon) cleanupWithReceipt(grant string, receipt *PendingWipeAck) (restored bool, err error) {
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
		return d.cleanHomes(grant, false, receipt)
	}
	err = d.desktopRun(false, func() error {
		var e error
		restored, e = d.cleanHomes(grant, false, receipt)
		return e
	})
	return
}

func (d *Daemon) wipe(msg hub.ServerMessage) hub.AgentMessage {
	if msg.GrantID == "" && d.state.GrantID != "" {
		msg.GrantID = d.state.GrantID
	}
	if msg.AccountID == "" && msg.GrantID == d.state.GrantID {
		msg.AccountID = d.state.AccountID
	}
	if msg.Generation < 0 {
		return wipeReply(msg, "wipe_ack", false, errors.New(badState))
	}
	if reply, ok := d.duplicate(msg, "wipe_ack"); ok {
		return reply
	}
	if msg.GrantID != "" && msg.GrantID == d.state.GrantID && msg.AccountID != "" && msg.AccountID != d.state.AccountID {
		return wipeReply(msg, "wipe_ack", false, errors.New(changedLogin))
	}
	if d.state.GrantID != "" && d.state.ManagedHomesSHA == "" {
		if err := d.checkUnlisted(); err != nil {
			return wipeReply(msg, "wipe_ack", false, err)
		}
	}
	receipt := &PendingWipeAck{DeviceID: d.connectedDevice, Type: "wipe_ack", GrantID: d.state.GrantID, AccountID: d.state.AccountID, Generation: msg.Generation, Server: d.ServerURL}
	// A resumed cleanup answers the server and device that ordered it.
	if plan := d.state.Cleanup; plan != nil && plan.Unclear {
		return wipeReply(msg, "wipe_ack", false, errors.New("上次清理未完成，请重启恢复"))
	}
	if plan := d.state.Cleanup; plan != nil && plan.Receipt != nil {
		if !plan.Receipt.boundTo(d) {
			return wipeReply(msg, "wipe_ack", false, errors.New("清理由其他连接发起，请重启完成"))
		}
		cp := *plan.Receipt
		receipt = &cp
	}
	restored, err := d.cleanupWithReceipt(msg.GrantID, receipt)
	if err == nil && d.state.GrantID == "" {
		if err = d.checkUnmarked(); err == nil {
			err = d.Writer.retireBackups()
		}
	}
	if err == nil && d.state.GrantID != "" && (d.state.GrantID == msg.GrantID || msg.GrantID == "") {
		receipt.RestoredBackup = restored
		err = d.clearWithReceipt(receipt)
	}
	return wipeReply(msg, "wipe_ack", restored, err)
}

func wipeReply(msg hub.ServerMessage, kind string, restored bool, err error) hub.AgentMessage {
	ack := hub.AgentMessage{
		Type: kind, GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation,
		Wiped: err == nil, RestoredBackup: restored,
	}
	if kind == "return_ack" && err == nil {
		ack.ReqID = fmt.Sprintf("return-%s-%d", msg.GrantID, msg.Generation)
	}
	if err != nil {
		log.Printf("%s 失败: %v", kind, err)
		ack.Error = oauth.SanitizeError(err)
	}
	return ack
}

func (d *Daemon) checkModeAFallback() {
	st := d.state
	if st.Cleanup != nil || st.Mode != store.GrantShare || st.GrantID == "" || st.Returning || st.OfflineWiped || d.httpReturning {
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
	if msg.GrantID == "" || msg.AccountID == "" || msg.Generation < 0 || d.httpReturning || d.state.ReturnWiped || d.state.Cleanup != nil {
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
		PendingWipeAck: d.state.PendingWipeAck, WipeHistory: d.state.WipeHistory,
		GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Generation: msg.Generation,
		DeviceSeq: seq, ATExpiresAt: msg.ATExpiresAt, LastRTHash: hashToken(strings.TrimSpace(msg.RefreshToken)),
		LastContactAt: d.state.LastContactAt,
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
		writeErr = d.Writer.applyPush(st, tokens, true)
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
		log.Printf("自动保存本机账号失败: %v", err)
		return
	}
	for _, slot := range sync.Added {
		d.emit(DaemonEvent{Kind: "personal_detected", Detail: personalDetectedDetail(slot)})
	}
}

func (d *Daemon) restoreParkedLeaseLocked(msg hub.ServerMessage) error {
	park := d.offlinePark
	if park == nil || park.GrantID != d.state.GrantID || park.AccountID != d.state.AccountID ||
		strings.TrimSpace(park.Tokens.RefreshToken) == "" {
		return errors.New("缺少与当前租约匹配的 offline-park.json，无法恢复")
	}
	if park.Generation > msg.Generation || msg.RequestUpload || d.pendingUpload != nil {
		if upload, err := d.scanLeaseFromPark("rt_upload"); err == nil && upload != nil && d.enqueue != nil {
			d.enqueue(*upload)
		}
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
	if d.state.OfflineWiped {
		return d.restoreParkedLeaseLocked(msg)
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
	if d.state.Cleanup != nil || d.state.Mode != store.GrantLease || d.state.GrantID == "" || d.state.ReturnWiped || d.state.OfflineWiped {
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
		if reply, ok := d.duplicate(msg, "return_ack"); ok {
			d.enqueue(reply)
			return
		}
		// A duplicate after restoration must never inspect the personal login.
		restored, err := d.guardedCleanup(msg.GrantID)
		d.enqueue(wipeReply(msg, "return_ack", restored, err))
		return
	}
	if d.state.Mode != store.GrantLease || d.httpReturning {
		return
	}
	if msg.AccountID != "" && d.state.AccountID != msg.AccountID {
		d.enqueue(wipeReply(msg, "return_ack", false, errors.New(changedLogin)))
		return
	}
	if d.state.ReturnUploadedGen > 0 {
		msg.Generation = d.state.ReturnUploadedGen
		d.finishWSReturn(msg)
		return
	}
	var upload *hub.AgentMessage
	var err error
	if d.state.OfflineWiped && d.offlinePark != nil {
		upload, err = d.scanLeaseFromPark("return_upload")
	} else {
		upload, err = d.scanLease("return_upload")
	}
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
	if msg.AccountID != "" && msg.AccountID != p.AccountID {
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
	msg.AccountID = d.state.AccountID
	newer, err := d.wipeForReturn(msg.Generation)
	if newer != nil {
		d.enqueue(*newer)
		return
	}
	restored := d.state.RestoredBackup
	if err == nil {
		err = d.clearWithReceipt(&PendingWipeAck{Type: "return_ack", GrantID: msg.GrantID, AccountID: d.state.AccountID, Generation: msg.Generation, RestoredBackup: restored})
	}
	d.enqueue(wipeReply(msg, "return_ack", restored, err))
	if err == nil {
		d.emit(DaemonEvent{Kind: "return_progress", Stage: "confirming", Detail: "本机清理完成，等待云端确认"})
	}
}

// wipeForReturn runs after phase 1 (or directly for a share). Record the
// server's acceptance before touching auth.json, then checkpoint the wipe so
// an interrupted HTTP confirmation can resume without reading a restored login.
func (d *Daemon) wipeForReturn(generation int64) (*hub.AgentMessage, error) {
	if d.state.ReturnWiped {
		if _, err := d.cleanHomes(d.state.GrantID, false, nil); err != nil {
			return nil, err
		}
		if d.stateDirty {
			return nil, d.saveLocalStateLocked()
		}
		return nil, nil
	}
	if d.state.OfflineWiped {
		// Credentials are already cleared from auth.json; finalize by removing offline-park.json
		// without ever writing the returning lease back to auth.json.
		if d.state.Mode == store.GrantLease {
			if generation < d.state.Generation {
				return nil, errors.New("归还期间凭据再次轮换，请重新上传")
			}
			d.state.ReturnUploadedGen = generation
		}
		d.state.Returning = true
		if err := d.saveLocalStateLocked(); err != nil {
			return nil, err
		}
		if _, err := d.guardedCleanup(d.state.GrantID); err != nil {
			return nil, err
		}
		if err := d.clearOfflinePark(); err != nil {
			return nil, err
		}
		d.state.ReturnWiped = true
		d.cachedShare = nil
		return nil, d.saveLocalStateLocked()
	}
	if d.state.Mode == store.GrantLease && generation < d.state.Generation {
		return nil, errors.New("归还期间凭据再次轮换，请重新上传")
	}
	var newer *hub.AgentMessage
	var restored bool
	opErr := d.desktopRun(false, func() error {
		if err := checkVolumes(d.Writer.Homes); err != nil {
			return err
		}
		if d.state.Mode == store.GrantLease {
			// Desktop apps are now stopped; re-check disk for any final rotation before wiping.
			m, err := d.Writer.ReadPrimaryMarker()
			if err == nil && m.ManagedBy == managedBy && m.GrantID == d.state.GrantID && m.Phase == phaseManaged {
				n, err := d.scanLease("")
				if n != nil || (err != nil && !errors.Is(err, os.ErrNotExist)) {
					newer = n
					return err
				}
			}
			d.state.ReturnUploadedGen = generation
		}
		d.state.Returning = true
		if err := d.saveLocalStateLocked(); err != nil {
			return err
		}
		r, err := d.cleanHomes(d.state.GrantID, false, nil)
		if err != nil {
			return err
		}
		if err := d.clearOfflinePark(); err != nil {
			return err
		}
		restored = r
		return nil
	})
	if newer != nil || opErr != nil {
		return newer, opErr
	}
	d.state.ReturnWiped, d.state.RestoredBackup = true, restored
	d.cachedShare = nil
	return nil, d.saveLocalStateLocked()
}

// VoluntaryReturn performs the same two phases as the stream. The actor is
// free to observe rotations and revocation while HTTP requests are in flight.
func (d *Daemon) VoluntaryReturn(ctx context.Context) error {
	if d.HTTPClient == nil || strings.TrimSpace(d.ServerURL) == "" {
		return errors.New("缺少服务端连接配置，无法完成归还")
	}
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
				if st.OfflineWiped && d.offlinePark != nil {
					upload, err = d.scanLeaseFromPark("return_upload")
				} else {
					upload, err = d.scanLease("return_upload")
				}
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
		d.serial(func() { d.returnStage = "uploading" })
		d.emit(DaemonEvent{Kind: "return_progress", Stage: "uploading", Detail: "正在上传"})
		generation = upload.Generation
		_, err = postJSON(ctx, d.HTTPClient, endpoint+"upload", map[string]any{
			"grantId": upload.GrantID, "accountId": upload.AccountID, "generation": generation,
			"accessToken": upload.AccessToken, "refreshToken": upload.RefreshToken, "idToken": upload.IDToken,
			"chatgptAccountId": upload.ChatGPTAccountID, "chatgptUserId": upload.ChatGPTUserID, "atExpiresAt": upload.ATExpiresAt,
		})
		if err != nil {
			d.serial(func() { d.returnStage = "failed" })
			d.emit(DaemonEvent{Kind: "return_progress", Stage: "failed", Retryable: true, Detail: "归还上传失败"})
			return fmt.Errorf("归还上传失败: %w", err)
		}
	}
	d.serial(func() {
		d.returnStage = "wiping"
	})
	d.emit(DaemonEvent{Kind: "return_progress", Stage: "wiping", Detail: "正在清理并恢复原登录"})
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
		d.serial(func() { d.returnStage = "failed" })
		d.emit(DaemonEvent{Kind: "return_progress", Stage: "failed", Retryable: true, Detail: "本地清理未完成"})
		return err
	}
	d.serial(func() { d.returnStage = "confirming" })
	d.emit(DaemonEvent{Kind: "return_progress", Stage: "confirming", Detail: "正在确认归还"})
	_, err = postJSON(ctx, d.HTTPClient, endpoint+"confirm", map[string]any{
		"grantId": st.GrantID, "accountId": st.AccountID, "generation": generation,
		"wiped": true, "restoredBackup": st.RestoredBackup,
	})
	if err != nil {
		d.serial(func() { d.returnStage = "failed" })
		d.emit(DaemonEvent{Kind: "return_progress", Stage: "failed", Retryable: true, Detail: "归还确认中断"})
		return fmt.Errorf("归还确认失败: %w", err)
	}
	d.serial(func() {
		if d.state.GrantID == st.GrantID {
			err = d.clearState()
		}
	})
	if err == nil {
		d.emit(DaemonEvent{Kind: "return_progress", Stage: "done", Detail: "已完成归还并恢复原登录"})
	}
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
