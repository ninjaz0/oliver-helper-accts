package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
)

// The usage channel is an independent, best-effort side channel: its
// handlers authenticate the device but never touch devices.last_seen_at,
// contact checks, lease liveness or any grant state, and they read accts.db
// at most once per request (a single grant lookup that releases the
// connection before usage.db is written).

const (
	usageMinIntervalSeconds = 30
	usageStatusMaxBytes     = 16 << 10
	usageDisabledRetryAfter = 300

	usageLimitWindow       = 10 * time.Minute
	usageBatchDeviceLimit  = 60
	usageBatchTenantLimit  = 60 * (int(usageLimitWindow/time.Second) / usageMinIntervalSeconds) // 60 continuously reporting devices
	usageStatusDeviceLimit = 12
	usageLimiterSweepEvery = time.Minute
)

// usageLimiter is a small fixed-window rate limiter for the usage channel.
type usageLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	windows   map[string]*usageWindow
	lastSweep time.Time
}

type usageWindow struct {
	start  time.Time
	length time.Duration
	n      int
}

type usageQuota struct {
	key    string
	max    int
	window time.Duration
}

func newUsageLimiter() *usageLimiter {
	return &usageLimiter{now: time.Now, windows: make(map[string]*usageWindow)}
}

// allow admits one request only if every quota has room, counting it against
// all of them; otherwise nothing is counted and the longest wait is returned.
func (l *usageLimiter) allow(quotas ...usageQuota) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) >= usageLimiterSweepEvery {
		for k, w := range l.windows {
			if now.Sub(w.start) >= w.length {
				delete(l.windows, k)
			}
		}
		l.lastSweep = now
	}
	var wait time.Duration
	for _, q := range quotas {
		w := l.windows[q.key]
		if w == nil || now.Sub(w.start) >= w.length {
			continue
		}
		if w.n >= q.max {
			wait = max(wait, w.start.Add(w.length).Sub(now))
		}
	}
	if wait > 0 {
		return false, wait
	}
	for _, q := range quotas {
		w := l.windows[q.key]
		if w == nil || now.Sub(w.start) >= w.length {
			w = &usageWindow{start: now, length: q.window}
			l.windows[q.key] = w
		}
		w.n++
	}
	return true, 0
}

// full returns how long a quota has no room, without counting anything.
func (l *usageLimiter) full(q usageQuota) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w, now := l.windows[q.key], l.now(); w != nil && now.Sub(w.start) < w.length && w.n >= q.max {
		return w.start.Add(w.length).Sub(now)
	}
	return 0
}

// admitUsage applies the rate limit, answering 429 + Retry-After on refusal.
func (s *Server) admitUsage(w http.ResponseWriter, quotas ...usageQuota) bool {
	return s.admit(w, "用量上报过于频繁，请稍后重试", quotas...)
}

func (s *Server) admit(w http.ResponseWriter, refusal string, quotas ...usageQuota) bool {
	ok, wait := s.usageLimits.allow(quotas...)
	if !ok {
		tooFrequent(w, refusal, wait)
	}
	return ok
}

func tooFrequent(w http.ResponseWriter, refusal string, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	writeErr(w, http.StatusTooManyRequests, refusal)
}

func (s *Server) usageEnabled() bool { return s.usageOn }

func (s *Server) handleAgentUsageConfig(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	if s.usageStore == nil || s.vault == nil {
		writeJSON(w, http.StatusOK, usage.UsageConfigResponse{Enabled: false})
		return
	}
	keyVer := s.usageStore.KeyVersion()
	resp := usage.UsageConfigResponse{
		Enabled:             false,
		KeyVersion:          keyVer,
		AcceptWindowSeconds: usage.AcceptWindowSeconds,
		MaxBatchEvents:      usage.MaxBatchEvents,
		MinIntervalSeconds:  usageMinIntervalSeconds,
	}
	if !s.usageEnabled() {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	key, err := s.vault.DeriveUsageDedupKey(s.store.InstallationID(), dev.TenantID, keyVer)
	if err != nil {
		log.Printf("usage dedup key derivation failed: %s", oauth.SanitizeError(err))
		writeErr(w, http.StatusInternalServerError, "服务端内部错误")
		return
	}
	receipt, err := s.vault.SealSecret("usage-origin", s.usageOriginScope(dev.TenantID, keyVer), dev.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "服务端内部错误")
		return
	}
	resp.OriginReceipt = base64.RawURLEncoding.EncodeToString(receipt)
	resp.ServerTimeMs = s.usageNow().UnixMilli()
	resp.Enabled = true
	resp.DedupKey = base64.StdEncoding.EncodeToString(key)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) usageOriginScope(tenant string, version int) string {
	return s.store.InstallationID() + "|" + tenant + "|" + strconv.Itoa(version)
}

func (s *Server) handleAgentUsageBatches(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	if s.usageStore == nil {
		w.Header().Set("Retry-After", strconv.Itoa(usageDisabledRetryAfter))
		writeErr(w, http.StatusServiceUnavailable, "用量采集服务未启用")
		return
	}
	if !s.usageEnabled() {
		w.Header().Set("Retry-After", strconv.Itoa(usageDisabledRetryAfter))
		writeErr(w, http.StatusServiceUnavailable, "用量采集已由服务端暂停")
		return
	}
	if !s.admitUsage(w,
		usageQuota{key: "batch/device/" + dev.ID, max: usageBatchDeviceLimit, window: usageLimitWindow},
		usageQuota{key: "batch/tenant/" + dev.TenantID, max: usageBatchTenantLimit, window: usageLimitWindow},
	) {
		return
	}
	// No compressed bodies: a small gzip payload could inflate without bound.
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		writeErr(w, http.StatusUnsupportedMediaType, "用量上报不接受压缩请求体")
		return
	}
	raw, ok := readUsageBody(w, r, usage.MaxBatchBytes)
	if !ok {
		return
	}
	var req usage.UsageBatchRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeErr(w, http.StatusBadRequest, "请求 JSON 格式有误")
		return
	}
	if len(req.Events) == 0 || len(req.Events) > usage.MaxBatchEvents {
		writeErr(w, http.StatusBadRequest, "单批事件数量必须为 1 到 "+strconv.Itoa(usage.MaxBatchEvents))
		return
	}
	// A receipt identifies an earlier enrollment. It never authenticates
	// a request or supplies the tenant, account, grant or time window.
	origin := dev.ID
	var late []usage.RejectedEvent
	if req.OriginReceipt != "" {
		sealed, err := base64.RawURLEncoding.Strict().DecodeString(req.OriginReceipt)
		if err != nil || s.vault == nil {
			writeErr(w, http.StatusForbidden, "用量来源无效")
			return
		}
		origin, err = s.vault.OpenSecret("usage-origin", s.usageOriginScope(dev.TenantID, req.KeyVersion), sealed)
		if err != nil || origin == "" || origin == dev.ID {
			writeErr(w, http.StatusForbidden, "用量来源无效")
			return
		}
		eligible := req.Events[:0]
		for _, event := range req.Events {
			if event.LoggedMs >= (dev.CreatedAt+1)*1000 {
				late = append(late, usage.RejectedEvent{EID: event.EID, Reason: usagestore.RejectOutsideGrantWindow})
				continue
			}
			eligible = append(eligible, event)
		}
		req.Events = eligible
	}
	seen := make(map[string]struct{}, usage.MaxBatchGrants)
	grantIDs := make([]string, 0, usage.MaxBatchGrants)
	for _, ev := range req.Events {
		if strings.TrimSpace(ev.GrantID) == "" {
			continue
		}
		if _, dup := seen[ev.GrantID]; dup {
			continue
		}
		seen[ev.GrantID] = struct{}{}
		grantIDs = append(grantIDs, ev.GrantID)
		if len(grantIDs) > usage.MaxBatchGrants {
			writeErr(w, http.StatusBadRequest, "单批授权数量不能超过 "+strconv.Itoa(usage.MaxBatchGrants))
			return
		}
	}
	// One read against accts.db; the connection is released before usage.db is written.
	infos, err := s.store.LookupGrantsForUsage(origin, grantIDs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	coverage, err := s.store.LookupBudgetCoverage(origin, grantIDs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	for id, c := range coverage {
		if _, live := infos[id]; !live && c.ClosedAt > 0 {
			infos[id] = c.UsageGrantInfo
		}
	}
	grants := make(map[string]usagestore.GrantAuth, len(infos))
	for id, g := range infos {
		if g.TenantID != dev.TenantID || g.DeviceID != origin {
			continue
		}
		c := coverage[id]
		grants[id] = usagestore.GrantAuth{Kind: g.Kind, PoolID: c.PoolID, ActiveRanges: c.Ranges, AccountID: g.AccountID, StartsAt: g.StartsAt, EndsAt: g.EndsAt, ClosedAt: g.ClosedAt}
	}
	resp, err := s.usageStore.IngestBatch(dev.TenantID, origin, req, grants)
	if err != nil {
		if rw, ok := w.(*responseStatus); ok {
			rw.msg = "usage ingest: " + err.Error()
		}
		log.Printf("usage ingest failed: %s", oauth.SanitizeError(err))
		writeErr(w, http.StatusInternalServerError, "用量入库失败，请稍后重试")
		return
	}
	resp.Rejected = append(resp.Rejected, late...)
	if len(resp.Accepted) > 0 {
		s.signalBudget()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAgentUsageStatus(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	if s.usageStore == nil {
		w.Header().Set("Retry-After", strconv.Itoa(usageDisabledRetryAfter))
		writeErr(w, http.StatusServiceUnavailable, "用量采集服务未启用")
		return
	}
	if !s.admitUsage(w, usageQuota{key: "status/device/" + dev.ID, max: usageStatusDeviceLimit, window: usageLimitWindow}) {
		return
	}
	raw, ok := readUsageBody(w, r, usageStatusMaxBytes)
	if !ok {
		return
	}
	var req usage.UsageStatusRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeErr(w, http.StatusBadRequest, "请求 JSON 格式有误")
		return
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "采集状态无效")
		return
	}
	if err := s.usageStore.UpsertDeviceStatus(dev.TenantID, dev.ID, req, false); err != nil {
		if rw, ok := w.(*responseStatus); ok {
			rw.msg = "usage status: " + err.Error()
		}
		log.Printf("usage status failed: %s", oauth.SanitizeError(err))
		writeErr(w, http.StatusInternalServerError, "服务端内部错误")
		return
	}
	if err := s.store.BudgetDeviceReport(dev.ID, req.State); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// readUsageBody reads a JSON body of at most limit bytes, answering 415 for a
// non-JSON content type and 413 when the body is too large (so the agent
// splits the batch instead of retrying it unchanged).
func readUsageBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, _ := mime.ParseMediaType(ct); mt != "application/json" {
			writeErr(w, http.StatusUnsupportedMediaType, "需要 application/json 请求体")
			return nil, false
		}
	}
	if r.ContentLength > limit {
		writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大，请拆分后重试")
		return nil, false
	}
	if r.Body == nil {
		writeErr(w, http.StatusBadRequest, "请求 JSON 格式有误")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大，请拆分后重试")
		} else {
			writeErr(w, http.StatusBadRequest, "读取请求体失败")
		}
		return nil, false
	}
	if int64(len(raw)) > limit {
		writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大，请拆分后重试")
		return nil, false
	}
	return raw, true
}
