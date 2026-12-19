package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type deviceFlow struct {
	ID              string
	Label           string
	ProxyURL        string
	MaxShared       int
	ReauthAccountID string
	UserCode        string
	VerificationURL string
	IntervalSec     int
	ExpiresAt       time.Time

	Status    string // pending | completed | failed | cancelled
	AccountID string
	Email     string
	PlanType  string
	Error     string

	cancel context.CancelFunc
}

type pkceFlow struct {
	ID              string
	Label           string
	ProxyURL        string
	MaxShared       int
	ReauthAccountID string
	State           string
	CodeVerifier    string
	RedirectURI     string
	ExpiresAt       time.Time
}

type flowManager struct {
	mu      sync.Mutex
	devices map[string]*deviceFlow
	pkces   map[string]*pkceFlow
}

func newFlowManager() *flowManager {
	return &flowManager{
		devices: make(map[string]*deviceFlow),
		pkces:   make(map[string]*pkceFlow),
	}
}

func (m *flowManager) cleanupLocked(now time.Time) {
	for id, f := range m.devices {
		if now.After(f.ExpiresAt.Add(10 * time.Minute)) {
			if f.cancel != nil {
				f.cancel()
			}
			delete(m.devices, id)
		}
	}
	for id, f := range m.pkces {
		if now.After(f.ExpiresAt) {
			delete(m.pkces, id)
		}
	}
}

func (s *Server) startDeviceFlow(ctx context.Context, label, proxyURL string, maxShared int, reauthAccountID string) (*deviceFlow, error) {
	if reauthAccountID != "" {
		acc, err := s.store.GetAccount(reauthAccountID)
		if err != nil {
			return nil, err
		}
		if proxyURL == "" {
			proxyURL = acc.ProxyURL
		}
		if label == "" {
			label = acc.Label
		}
		if maxShared <= 0 {
			maxShared = acc.MaxShared
		}
	}
	ch, err := s.oauth.StartDeviceAuth(ctx, proxyURL)
	if err != nil {
		return nil, err
	}

	flowCtx, cancel := context.WithDeadline(context.Background(), ch.ExpiresAt)
	f := &deviceFlow{
		ID:              store.NewID("flow"),
		Label:           label,
		ProxyURL:        proxyURL,
		MaxShared:       maxShared,
		ReauthAccountID: reauthAccountID,
		UserCode:        ch.UserCode,
		VerificationURL: ch.VerificationURL,
		IntervalSec:     ch.IntervalSec,
		ExpiresAt:       ch.ExpiresAt,
		Status:          "pending",
		cancel:          cancel,
	}

	s.flows.mu.Lock()
	s.flows.cleanupLocked(s.store.Now())
	s.flows.devices[f.ID] = f
	s.flows.mu.Unlock()

	go s.pollDeviceFlow(flowCtx, f.ID, ch.DeviceAuthID, ch.UserCode, proxyURL, time.Duration(ch.IntervalSec)*time.Second)
	return f, nil
}

func (s *Server) pollDeviceFlow(ctx context.Context, flowID, deviceAuthID, userCode, proxyURL string, interval time.Duration) {
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	misses := 0
	for {
		select {
		case <-ctx.Done():
			s.flows.mu.Lock()
			if f, ok := s.flows.devices[flowID]; ok && f.Status == "pending" {
				if ctx.Err() == context.DeadlineExceeded {
					f.Status = "failed"
					f.Error = "设备码已过期，请重新发起登录"
				} else {
					f.Status = "cancelled"
				}
			}
			s.flows.mu.Unlock()
			return
		case <-time.After(interval):
		}

		res, err := s.oauth.PollDeviceAuthOnce(ctx, deviceAuthID, userCode, proxyURL)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			misses++
			if misses >= 5 {
				s.finishDeviceFlowError(flowID, fmt.Sprintf("轮询设备码授权失败: %v", err))
				return
			}
			continue
		}
		misses = 0
		if res.Pending {
			continue
		}

		exCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		authRes, err := s.oauth.ExchangeDeviceCode(exCtx, res.AuthorizationCode, res.CodeVerifier, proxyURL)
		cancel()
		if err != nil {
			s.finishDeviceFlowError(flowID, fmt.Sprintf("换取 OAuth 令牌失败: %v", err))
			return
		}

		s.flows.mu.Lock()
		f, ok := s.flows.devices[flowID]
		if !ok || f.Status != "pending" {
			s.flows.mu.Unlock()
			return
		}
		label, proxy, maxSh, reauthID := f.Label, f.ProxyURL, f.MaxShared, f.ReauthAccountID
		s.flows.mu.Unlock()

		accID, prevRT, wipedDevices, err := s.store.UpsertAccount(store.AccountUpsertInput{
			ReauthAccountID:  reauthID,
			Label:            label,
			Email:            authRes.UserInfo.Email,
			ChatGPTAccountID: authRes.UserInfo.ChatGPTAccountID,
			ChatGPTUserID:    authRes.UserInfo.ChatGPTUserID,
			OrgID:            authRes.UserInfo.OrgID,
			PlanType:         authRes.UserInfo.PlanType,
			ProxyURL:         proxy,
			MaxShared:        maxSh,
			ATExpiresAt:      authRes.ATExpiresAt,
			Bundle:           authRes.Bundle,
			SourceKind:       "login",
			Detail:           "通过设备码完成 OAuth 授权",
			Actor:            "platform",
		})
		if err != nil {
			s.finishDeviceFlowError(flowID, fmt.Sprintf("写入保险库失败: %v", err))
			return
		}

		s.postReloginCleanup(accID, prevRT, proxy, wipedDevices)

		s.flows.mu.Lock()
		if cur, ok := s.flows.devices[flowID]; ok {
			cur.Status = "completed"
			cur.AccountID = accID
			cur.Email = authRes.UserInfo.Email
			cur.PlanType = authRes.UserInfo.PlanType
			if cur.cancel != nil {
				cur.cancel()
			}
		}
		s.flows.mu.Unlock()
		return
	}
}

func (s *Server) finishDeviceFlowError(flowID, msg string) {
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	if f, ok := s.flows.devices[flowID]; ok && f.Status == "pending" {
		f.Status = "failed"
		f.Error = msg
		if f.cancel != nil {
			f.cancel()
		}
	}
}

func (s *Server) startPKCEFlow(label, proxyURL string, maxShared int, reauthAccountID string) (*pkceFlow, *oauth.PKCEChallenge, error) {
	if reauthAccountID != "" {
		acc, err := s.store.GetAccount(reauthAccountID)
		if err != nil {
			return nil, nil, err
		}
		if proxyURL == "" {
			proxyURL = acc.ProxyURL
		}
		if label == "" {
			label = acc.Label
		}
		if maxShared <= 0 {
			maxShared = acc.MaxShared
		}
	}
	ch, err := s.oauth.StartPKCE()
	if err != nil {
		return nil, nil, err
	}
	pf := &pkceFlow{
		ID:              store.NewID("pkce"),
		Label:           label,
		ProxyURL:        proxyURL,
		MaxShared:       maxShared,
		ReauthAccountID: reauthAccountID,
		State:           ch.State,
		CodeVerifier:    ch.CodeVerifier,
		RedirectURI:     ch.RedirectURI,
		ExpiresAt:       ch.ExpiresAt,
	}
	s.flows.mu.Lock()
	s.flows.cleanupLocked(s.store.Now())
	s.flows.pkces[pf.ID] = pf
	s.flows.mu.Unlock()
	return pf, ch, nil
}
