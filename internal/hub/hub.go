package hub

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Application-level WebSocket close codes so the Agent distinguishes confirmed
// permanent revocation from certificate expiry, connection replacement, or
// transient network/database errors.
const (
	CloseCodeDeviceRevoked websocket.StatusCode = 4001
	CloseCodeCertExpired   websocket.StatusCode = 4002
	CloseCodeReplaced      websocket.StatusCode = 4003
	CloseCodeServerClosing websocket.StatusCode = 4004
)

// ServerMessage is sent from the Control Plane to a connected Agent over WebSocket.
type ServerMessage struct {
	PreviousGrantID  string `json:"previousGrantId,omitempty"`
	ReqID            string `json:"reqId,omitempty"`
	ConnID           uint64 `json:"connId,omitempty"`
	Decision         string `json:"decision,omitempty"`
	Type             string `json:"type"` // welcome | heartbeat_ack | token_push | grant_state | grants_updated | upload_ack | return_uploaded | wipe | lease_return | revoked | ping
	ServerTime       string `json:"serverTime,omitempty"`
	DeviceID         string `json:"deviceId,omitempty"`
	TenantID         string `json:"tenantId,omitempty"`
	GrantID          string `json:"grantId,omitempty"`
	AccountID        string `json:"accountId,omitempty"`
	Mode             string `json:"mode,omitempty"`   // share | lease
	Status           string `json:"status,omitempty"` // active | returning | revoked | expired
	Generation       int64  `json:"generation,omitempty"`
	DeviceSeq        int64  `json:"deviceSeq,omitempty"`
	Email            string `json:"email,omitempty"`
	PlanType         string `json:"planType,omitempty"`
	ChatGPTAccountID string `json:"chatgptAccountId,omitempty"`
	ChatGPTUserID    string `json:"chatgptUserId,omitempty"`
	IDToken          string `json:"idToken,omitempty"`
	AccessToken      string `json:"accessToken,omitempty"`
	RefreshToken     string `json:"refreshToken,omitempty"`
	ATExpiresAt      string `json:"atExpiresAt,omitempty"`
	EndsAt           string `json:"endsAt,omitempty"`
	// Set on v2 decisions: until when usage must be verified again, empty for
	// no such deadline. EndsAt already includes it.
	VerifyBy *string `json:"verifyBy,omitempty"`
	// Login is "device" on a push for a card that the computer signed in to
	// itself. It has the tokens, and Generation is the version of its login.
	Login string `json:"login,omitempty"`
	// GraceSeconds is how long such a computer may go on without contact.
	GraceSeconds  int64  `json:"graceSeconds,omitempty"`
	Reason        string `json:"reason,omitempty"`
	OK            bool   `json:"ok,omitempty"`
	Error         string `json:"error,omitempty"`
	RequestUpload bool   `json:"requestUpload,omitempty"`
}

// AgentMessage is sent from a connected Agent to the Control Plane over WebSocket.
type AgentMessage struct {
	BudgetResumeID   string         `json:"budgetResumeId,omitempty"`
	BudgetCapable    bool           `json:"budgetCapable,omitempty"`
	PreviousGrantID  string         `json:"previousGrantId,omitempty"`
	AcceptChanges    bool           `json:"acceptChanges,omitempty"`
	ReqID            string         `json:"reqId,omitempty"`
	Intent           string         `json:"intent,omitempty"`
	DeviceSeq        int64          `json:"deviceSeq,omitempty"`
	Type             string         `json:"type"` // heartbeat | ack | pull_request | rt_upload | return_upload | return_ack | wipe_ack
	GrantID          string         `json:"grantId,omitempty"`
	AccountID        string         `json:"accountId,omitempty"`
	Mode             string         `json:"mode,omitempty"`
	Generation       int64          `json:"generation,omitempty"`
	OK               bool           `json:"ok"`
	Reason           string         `json:"reason,omitempty"`
	Error            string         `json:"error,omitempty"`
	AccessToken      string         `json:"accessToken,omitempty"`
	RefreshToken     string         `json:"refreshToken,omitempty"`
	IDToken          string         `json:"idToken,omitempty"`
	ChatGPTAccountID string         `json:"chatgptAccountId,omitempty"`
	ChatGPTUserID    string         `json:"chatgptUserId,omitempty"`
	ATExpiresAt      string         `json:"atExpiresAt,omitempty"`
	LocalRTHash      string         `json:"localRtHash,omitempty"`
	Wiped            bool           `json:"wiped,omitempty"`
	RestoredBackup   bool           `json:"restoredBackup,omitempty"`
	AppInfo          *store.AppInfo `json:"appInfo,omitempty"`
}

// CloseDirective instructs a connection's writer goroutine to flush an optional
// final message (such as revoked) before sending a specific WebSocket close code.
type CloseDirective struct {
	FinalMsg *ServerMessage
	Code     websocket.StatusCode
	Reason   string
}

// BuildTokenPush constructs a token_push payload enforcing the Single Refresh Owner boundary:
// - Mode A ("share") ALWAYS receives the placeholder refresh_token; the real RT never leaves the server.
// - Mode B ("lease") receives the real refresh_token ONLY when the account is leased to g.DeviceID.
func BuildTokenPush(g store.Grant, acc store.Account, bundle vault.TokenBundle) ServerMessage {
	rt := vault.PlaceholderRefreshToken
	if g.Kind == store.GrantLease && g.Status == store.GrantStatusActive && acc.Mode == store.ModeLeased && acc.RefreshOwner == store.DeviceOwner(g.DeviceID) {
		rt = bundle.RefreshToken
	}
	cgAccID := bundle.ChatGPTAccountID
	if cgAccID == "" {
		cgAccID = acc.ChatGPTAccountID
	}
	login := ""
	if acc.OwnLogin {
		login, rt, bundle = store.LoginDevice, "", vault.TokenBundle{}
	}
	return ServerMessage{
		Login:            login,
		Type:             "token_push",
		GrantID:          g.ID,
		AccountID:        acc.ID,
		Mode:             g.Kind,
		Status:           g.Status,
		Generation:       acc.Generation,
		DeviceSeq:        g.DeviceSeq,
		Email:            acc.Email,
		PlanType:         acc.PlanType,
		ChatGPTAccountID: cgAccID,
		ChatGPTUserID:    acc.ChatGPTUserID,
		IDToken:          bundle.IDToken,
		AccessToken:      bundle.AccessToken,
		RefreshToken:     rt,
		ATExpiresAt:      store.FormatTime(acc.ATExpiresAt),
		EndsAt:           store.FormatTime(g.EndsAt),
	}
}

// BuildGrantState builds a non-destructive Mode B reconnect status message so the
// server never overwrites a newer locally rotated RT on a leased device.
func BuildGrantState(g store.Grant, acc store.Account, requestUpload bool) ServerMessage {
	return ServerMessage{
		Type:             "grant_state",
		GrantID:          g.ID,
		AccountID:        acc.ID,
		Mode:             g.Kind,
		Status:           g.Status,
		Generation:       acc.Generation,
		DeviceSeq:        g.DeviceSeq,
		Email:            acc.Email,
		PlanType:         acc.PlanType,
		ChatGPTAccountID: acc.ChatGPTAccountID,
		ChatGPTUserID:    acc.ChatGPTUserID,
		ATExpiresAt:      store.FormatTime(acc.ATExpiresAt),
		EndsAt:           store.FormatTime(g.EndsAt),
		RequestUpload:    requestUpload,
	}
}

type Session struct {
	Stopped   bool
	ID        uint64
	Protocol  int
	Activated bool
	GrantID   string
	Seq       int64
}

type connEntry struct {
	Session

	send           chan ServerMessage
	closeCh        chan CloseDirective
	closeFn        func()
	closing        bool
	acceptsChanges bool
	offer          *ServerMessage
	offerUntil     time.Time
}

// Hub tracks online Agent WebSocket connections and delivers real-time server commands.
type Hub struct {
	OnPushFailure func(string)
	mu            sync.RWMutex
	conns         map[string]*connEntry
	seq           atomic.Uint64
}

func New() *Hub {
	return &Hub{conns: make(map[string]*connEntry)}
}

// Register binds a device connection (legacy helper; prefers RegisterManaged for close-code delivery).
func (h *Hub) Register(deviceID string, send chan ServerMessage, closeFn func()) uint64 {
	return h.RegisterManaged(deviceID, send, nil, closeFn)
}

// RegisterManaged binds a device connection with a dedicated CloseDirective channel
// so DisconnectWithCode / CloseAll / connection replacement can deliver final frames cleanly.
func (h *Hub) RegisterManaged(deviceID string, send chan ServerMessage, closeCh chan CloseDirective, closeFn func()) uint64 {
	return h.RegisterSession(deviceID, 1, send, closeCh, closeFn)
}

func (h *Hub) RegisterSession(deviceID string, protocol int, send chan ServerMessage, closeCh chan CloseDirective, closeFn func()) uint64 {
	id := h.seq.Add(1)
	h.mu.Lock()
	prev := h.conns[deviceID]
	if prev != nil {
		prev.closing = true
	}
	h.conns[deviceID] = &connEntry{
		Session: Session{ID: id, Protocol: protocol, Activated: protocol == 1},
		send:    send,
		closeCh: closeCh,
		closeFn: closeFn,
	}
	h.mu.Unlock()
	if prev != nil {
		signalClose(prev, CloseDirective{
			Code:   CloseCodeReplaced,
			Reason: "replaced by newer connection",
		})
	}
	return id
}

// Unregister removes a connection if it is still the active entry for deviceID.
func (h *Hub) Unregister(deviceID string, connID uint64) {
	h.mu.Lock()
	if cur, ok := h.conns[deviceID]; ok && cur.ID == connID {
		cur.closing = true
		delete(h.conns, deviceID)
	}
	h.mu.Unlock()
}

func (h *Hub) Current(deviceID string) Session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if e := h.conns[deviceID]; e != nil && !e.closing {
		return e.Session
	}
	return Session{}
}

func (h *Hub) IsCurrentConn(deviceID string, id uint64) bool {
	return id != 0 && h.Current(deviceID).ID == id
}

func (h *Hub) IsOnline(deviceID string) bool           { return h.IsDispatchEligible(deviceID) }
func (h *Hub) IsDispatchEligible(deviceID string) bool { return h.Current(deviceID).Activated }

// Hosting lists the devices that a grant is active on.
func (h *Hub) Hosting() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []string
	for id, e := range h.conns {
		if !e.closing && e.Activated {
			out = append(out, id)
		}
	}
	return out
}

func (h *Hub) SetActivated(deviceID string, id uint64, value bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.conns[deviceID]
	if e == nil || e.closing || e.ID != id || e.Stopped {
		return false
	}
	e.offer = nil
	e.Activated = value
	if !value {
		e.GrantID = ""
		e.Seq = 0
	}
	return true
}

func (h *Hub) Deactivate(deviceID string, id uint64) bool { return h.SetActivated(deviceID, id, false) }

// Retire only the authorization that finished returning. The device may
// have already verified another grant on this socket.
func (h *Hub) Retire(deviceID string, session Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.conns[deviceID]; e != nil && e.Protocol == 2 && e.Session == session {
		e.offer = nil
		e.Activated = false
		e.GrantID = ""
		e.Seq = 0
	}
}

func (h *Hub) Stop(deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.conns[deviceID]; e != nil {
		e.offer = nil
		e.Stopped = true
		e.Activated = false
	}
}

// Opt in on the verified socket. Older agents continue to receive list updates.
func (h *Hub) EnableChanges(device string, conn uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.conns[device]; e != nil && e.ID == conn && e.Protocol == 2 && !e.Stopped && !e.closing {
		e.acceptsChanges = true
	}
}

// OfferChange atomically retires the old delivery route and queues only the
// identifiers of an approved rotation. A reconnect cannot inherit the offer.
func (h *Hub) OfferChange(session Session, previous string, g store.Grant) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.conns[g.DeviceID]
	if e == nil || e.Session != session || !e.acceptsChanges || e.closing || e.Stopped || !e.Activated ||
		previous == "" || e.GrantID != previous || g.Status != store.GrantStatusActive || (g.Kind != store.GrantShare && !(g.Kind == store.GrantLease && g.ID == previous)) ||
		g.ID == "" || g.TenantID == "" || g.AccountID == "" || g.DeviceSeq <= e.Seq {
		return false
	}
	m := ServerMessage{Type: "grant_changed", ConnID: e.ID, DeviceID: g.DeviceID, TenantID: g.TenantID, PreviousGrantID: previous, GrantID: g.ID, AccountID: g.AccountID, Mode: g.Kind, DeviceSeq: g.DeviceSeq}
	select {
	case e.send <- m:
		e.Activated = false
		e.offer = &m
		e.offerUntil = time.Now().Add(15 * time.Second)
		return true
	default:
		return false
	}
}

// Old frames already in transit must neither renew the old grant nor tear down
// the connection while the replacement is being verified.
func (h *Hub) Replacing(device string, conn uint64, msg AgentMessage) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	e := h.conns[device]
	return e != nil && e.ID == conn && e.offer != nil && !e.Stopped && !e.closing && time.Now().Before(e.offerUntil) && msg.GrantID == e.GrantID && msg.DeviceSeq == e.Seq
}

func (h *Hub) TakeChange(device, tenant string, conn uint64, msg AgentMessage) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.conns[device]
	if e == nil || e.ID != conn || e.offer == nil || e.closing || e.Stopped {
		return false
	}
	m := e.offer
	e.offer = nil
	return time.Now().Before(e.offerUntil) && m.TenantID == tenant && m.PreviousGrantID == msg.PreviousGrantID &&
		m.GrantID == msg.GrantID && m.Mode == msg.Mode && m.DeviceSeq == msg.DeviceSeq && m.AccountID == msg.AccountID
}

// Activate queues the confirmation before exposing this session to dispatch.
// Even concurrent broadcasts must follow the confirmation in the same FIFO.
func (h *Hub) Activate(deviceID string, id uint64, ack ServerMessage) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.conns[deviceID]
	if e == nil || e.closing || e.ID != id || e.Stopped || e.Protocol != 2 || ack.GrantID == "" {
		return false
	}
	select {
	case e.send <- ack:
		e.offer = nil
		e.GrantID, e.Seq, e.Activated = ack.GrantID, ack.DeviceSeq, true
		return true
	default:
		if h.OnPushFailure != nil {
			h.OnPushFailure(deviceID)
		}
		return false
	}
}

type SendStatus string

const (
	SendQueued    SendStatus = "queued"
	SendOffline   SendStatus = "offline"
	SendQueueFull SendStatus = "queue_full"
	SendMismatch  SendStatus = "mismatch"
)

func (h *Hub) Send(deviceID string, msg ServerMessage) bool {
	return h.SendWithStatus(deviceID, msg) == SendQueued
}

func (h *Hub) SendTo(deviceID string, id uint64, msg ServerMessage) bool {
	return h.SendToWithStatus(deviceID, id, msg) == SendQueued
}

func (h *Hub) SendWithStatus(deviceID string, msg ServerMessage) SendStatus {
	return h.sendStatus(deviceID, 0, msg)
}

func (h *Hub) SendToWithStatus(deviceID string, id uint64, msg ServerMessage) SendStatus {
	if id == 0 {
		return SendMismatch
	}
	return h.sendStatus(deviceID, id, msg)
}

func (h *Hub) sendStatus(deviceID string, id uint64, msg ServerMessage) SendStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.conns[deviceID]
	if e == nil || e.closing || !e.Activated {
		return SendOffline
	}
	if id != 0 && id != e.ID {
		return SendMismatch
	}
	if e.Protocol >= 2 && (msg.Type == "token_push" || msg.Type == "grant_state") && (e.GrantID != msg.GrantID || e.Seq != msg.DeviceSeq) {
		return SendMismatch
	}
	if e.Protocol >= 2 && (msg.Type == "wipe" || msg.Type == "lease_return") {
		if msg.GrantID != e.GrantID {
			return SendMismatch
		}
		if msg.Type == "wipe" {
			e.Activated = false
		}
	}
	select {
	case e.send <- msg:
		return SendQueued
	default:
		if h.OnPushFailure != nil {
			h.OnPushFailure(deviceID)
		}
		return SendQueueFull
	}
}

// Disconnect terminates deviceID with CloseCodeDeviceRevoked after attempting to deliver finalMsg.
func (h *Hub) Disconnect(deviceID string, finalMsg *ServerMessage) {
	h.DisconnectWithCode(deviceID, CloseCodeDeviceRevoked, "device revoked", finalMsg)
}

// DisconnectWithCode marks the connection closing, removes it from the active map,
// and delivers a CloseDirective so the writer can flush finalMsg before closing the socket.
func (h *Hub) DisconnectWithCode(deviceID string, code websocket.StatusCode, reason string, finalMsg *ServerMessage) {
	h.mu.Lock()
	entry := h.conns[deviceID]
	if entry != nil {
		entry.closing = true
		delete(h.conns, deviceID)
	}
	h.mu.Unlock()
	if entry == nil {
		return
	}
	signalClose(entry, CloseDirective{
		FinalMsg: finalMsg,
		Code:     code,
		Reason:   reason,
	})
}

// CloseAll gracefully closes all active device streams (used during server shutdown).
func (h *Hub) CloseAll(code websocket.StatusCode, reason string) {
	h.mu.Lock()
	entries := make([]*connEntry, 0, len(h.conns))
	for id, entry := range h.conns {
		entry.closing = true
		entries = append(entries, entry)
		delete(h.conns, id)
	}
	h.mu.Unlock()
	for _, entry := range entries {
		signalClose(entry, CloseDirective{Code: code, Reason: reason})
	}
}

func signalClose(entry *connEntry, dir CloseDirective) {
	if entry.closeCh != nil {
		select {
		case entry.closeCh <- dir:
			return
		default:
		}
	}
	if dir.FinalMsg != nil && entry.send != nil {
		select {
		case entry.send <- *dir.FinalMsg:
		default:
		}
	}
	if entry.closeFn != nil {
		entry.closeFn()
	}
}
