package hub

import (
	"sync"
	"sync/atomic"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// ServerMessage is sent from the Control Plane to a connected Agent over WebSocket.
type ServerMessage struct {
	Type             string `json:"type"` // welcome | token_push | wipe | lease_return | revoked | ping
	ServerTime       string `json:"serverTime,omitempty"`
	DeviceID         string `json:"deviceId,omitempty"`
	TenantID         string `json:"tenantId,omitempty"`
	GrantID          string `json:"grantId,omitempty"`
	AccountID        string `json:"accountId,omitempty"`
	Mode             string `json:"mode,omitempty"` // share | lease
	Generation       int64  `json:"generation,omitempty"`
	Email            string `json:"email,omitempty"`
	PlanType         string `json:"planType,omitempty"`
	ChatGPTAccountID string `json:"chatgptAccountId,omitempty"`
	IDToken          string `json:"idToken,omitempty"`
	AccessToken      string `json:"accessToken,omitempty"`
	RefreshToken     string `json:"refreshToken,omitempty"`
	ATExpiresAt      string `json:"atExpiresAt,omitempty"`
	EndsAt           string `json:"endsAt,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// AgentMessage is sent from a connected Agent to the Control Plane over WebSocket.
type AgentMessage struct {
	Type             string         `json:"type"` // heartbeat | ack | pull_request | rt_upload | return_ack | wipe_ack
	GrantID          string         `json:"grantId,omitempty"`
	AccountID        string         `json:"accountId,omitempty"`
	Generation       int64          `json:"generation,omitempty"`
	OK               bool           `json:"ok,omitempty"`
	Reason           string         `json:"reason,omitempty"`
	Error            string         `json:"error,omitempty"`
	AccessToken      string         `json:"accessToken,omitempty"`
	RefreshToken     string         `json:"refreshToken,omitempty"`
	IDToken          string         `json:"idToken,omitempty"`
	ChatGPTAccountID string         `json:"chatgptAccountId,omitempty"`
	ATExpiresAt      string         `json:"atExpiresAt,omitempty"`
	Wiped            bool           `json:"wiped,omitempty"`
	RestoredBackup   bool           `json:"restoredBackup,omitempty"`
	AppInfo          *store.AppInfo `json:"appInfo,omitempty"`
}

// BuildTokenPush constructs a token_push payload enforcing the Single Refresh Owner boundary:
// - Mode A ("share") ALWAYS receives the placeholder refresh_token; the real RT never leaves the server.
// - Mode B ("lease") receives the real refresh_token ONLY when the account is leased to g.DeviceID.
func BuildTokenPush(g store.Grant, acc store.Account, bundle vault.TokenBundle) ServerMessage {
	rt := vault.PlaceholderRefreshToken
	if g.Kind == store.GrantLease && acc.Mode == store.ModeLeased && acc.RefreshOwner == store.DeviceOwner(g.DeviceID) {
		rt = bundle.RefreshToken
	}
	cgAccID := bundle.ChatGPTAccountID
	if cgAccID == "" {
		cgAccID = acc.ChatGPTAccountID
	}
	return ServerMessage{
		Type:             "token_push",
		GrantID:          g.ID,
		AccountID:        acc.ID,
		Mode:             g.Kind,
		Generation:       acc.Generation,
		Email:            acc.Email,
		PlanType:         acc.PlanType,
		ChatGPTAccountID: cgAccID,
		IDToken:          bundle.IDToken,
		AccessToken:      bundle.AccessToken,
		RefreshToken:     rt,
		ATExpiresAt:      store.FormatTime(acc.ATExpiresAt),
		EndsAt:           store.FormatTime(g.EndsAt),
	}
}

type connEntry struct {
	id      uint64
	send    chan ServerMessage
	closeFn func()
}

// Hub tracks online Agent WebSocket connections and delivers real-time server commands.
type Hub struct {
	mu    sync.RWMutex
	conns map[string]*connEntry
	seq   atomic.Uint64
}

func New() *Hub {
	return &Hub{conns: make(map[string]*connEntry)}
}

// Register binds a device connection, replacing and closing any older connection for the same deviceID.
func (h *Hub) Register(deviceID string, send chan ServerMessage, closeFn func()) uint64 {
	id := h.seq.Add(1)
	h.mu.Lock()
	prev := h.conns[deviceID]
	h.conns[deviceID] = &connEntry{id: id, send: send, closeFn: closeFn}
	h.mu.Unlock()
	if prev != nil && prev.closeFn != nil {
		prev.closeFn()
	}
	return id
}

// Unregister removes a connection if it is still the active entry for deviceID.
func (h *Hub) Unregister(deviceID string, connID uint64) {
	h.mu.Lock()
	if cur, ok := h.conns[deviceID]; ok && cur.id == connID {
		delete(h.conns, deviceID)
	}
	h.mu.Unlock()
}

// IsOnline reports whether deviceID currently holds a live WebSocket stream.
func (h *Hub) IsOnline(deviceID string) bool {
	h.mu.RLock()
	_, ok := h.conns[deviceID]
	h.mu.RUnlock()
	return ok
}

// Send queues msg for delivery to deviceID. Returns true if the device is online and accepted the message.
func (h *Hub) Send(deviceID string, msg ServerMessage) bool {
	h.mu.RLock()
	entry := h.conns[deviceID]
	h.mu.RUnlock()
	if entry == nil {
		return false
	}
	select {
	case entry.send <- msg:
		return true
	default:
		return false
	}
}

// Disconnect optionally enqueues a final message (e.g. revoked) and closes the device stream.
func (h *Hub) Disconnect(deviceID string, finalMsg *ServerMessage) {
	h.mu.Lock()
	entry := h.conns[deviceID]
	delete(h.conns, deviceID)
	h.mu.Unlock()
	if entry == nil {
		return
	}
	if finalMsg != nil {
		select {
		case entry.send <- *finalMsg:
		default:
		}
	}
	if entry.closeFn != nil {
		entry.closeFn()
	}
}
