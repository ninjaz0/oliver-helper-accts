package agent_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type mockDesktopController struct {
	mu       sync.Mutex
	running  []agent.DesktopApp
	stopErr  error
	launchEr error
	events   []string // records "stop", "relaunch", or custom test markers
	stops    int
	launches int
}

func (m *mockDesktopController) StopRunning(bool) ([]agent.DesktopApp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stops++
	m.events = append(m.events, "stop")
	if len(m.running) == 0 {
		return nil, m.stopErr
	}
	return append([]agent.DesktopApp(nil), m.running...), m.stopErr
}

func (m *mockDesktopController) Relaunch(apps []agent.DesktopApp) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.launches++
	m.events = append(m.events, "relaunch")
	return m.launchEr
}

func (m *mockDesktopController) counts() (stops, launches int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stops, m.launches
}

func (m *mockDesktopController) snapshotEvents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func sharePush(grantID, accountID string, gen int64, accessTok string) hub.ServerMessage {
	return hub.ServerMessage{
		Type:             "token_push",
		GrantID:          grantID,
		AccountID:        accountID,
		Mode:             store.GrantShare,
		Status:           store.GrantStatusActive,
		Generation:       gen,
		Email:            accountID + "@example.com",
		PlanType:         "plus",
		ChatGPTAccountID: "cg-" + accountID,
		ChatGPTUserID:    "usr-" + accountID,
		IDToken:          identityToken("cg-"+accountID, "usr-"+accountID),
		AccessToken:      accessTok,
		RefreshToken:     "server-managed-refresh-token",
		ATExpiresAt:      time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
	}
}

func TestDesktopManagerDebounceAndFailureEvent(t *testing.T) {
	mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "ChatGPT", Path: "/Applications/ChatGPT.app"}}}
	mgr := agent.NewDesktopManager(mockDesk)
	mgr.Debounce = 60 * time.Millisecond

	var notified atomic.Int32
	mgr.SetOnRestart(func(apps []agent.DesktopApp, err error) {
		if err == nil && len(apps) == 1 {
			notified.Add(1)
		}
	})

	// Two rapid mutations within debounce window must coalesce into 1 relaunch!
	_ = mgr.Run(false, func() error {
		mockDesk.mu.Lock()
		mockDesk.events = append(mockDesk.events, "write-1")
		mockDesk.mu.Unlock()
		return nil
	})
	_ = mgr.Run(false, func() error {
		mockDesk.mu.Lock()
		mockDesk.events = append(mockDesk.events, "write-2")
		mockDesk.mu.Unlock()
		return nil
	})
	eventually(t, func() bool { return notified.Load() == 1 })
	_, launches := mockDesk.counts()
	if launches != 1 {
		t.Fatalf("expected debounced single relaunch, got %d", launches)
	}
	evs := mockDesk.snapshotEvents()
	// Verify stop preceded write-1, and relaunch came strictly AFTER write-2.
	if len(evs) < 4 || evs[0] != "stop" || evs[len(evs)-1] != "relaunch" {
		t.Fatalf("unexpected stop/write/relaunch ordering: %v", evs)
	}

	// Failure callback fires when Relaunch returns an error.
	mockDesk.launchEr = errors.New("open failed")
	var gotErr atomic.Bool
	mgr.SetOnRestart(func(_ []agent.DesktopApp, err error) {
		if err != nil {
			gotErr.Store(true)
		}
	})
	_ = mgr.Run(true, func() error { return nil })
	if !gotErr.Load() {
		t.Fatal("expected failure callback on relaunch error")
	}
}
