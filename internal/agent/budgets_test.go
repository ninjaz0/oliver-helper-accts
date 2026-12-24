package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

func TestBudgetCheckOnlyWhenEnforcementStarts(t *testing.T) {
	observe := []RemoteBudget{{ID: "rule", State: "observe"}}
	enforce := []RemoteBudget{{ID: "rule", State: "enforce"}}
	next := []RemoteBudget{{ID: "rule", State: "enforce", CheckedAt: 20, Used: 4}}
	if startsBudgetCheck(nil, observe) || !startsBudgetCheck(observe, enforce) || startsBudgetCheck(enforce, next) ||
		!startsBudgetCheck(next, append(next, RemoteBudget{ID: "second", State: "enforce"})) || startsBudgetCheck(next, nil) {
		t.Fatal("expected a recheck only for a newly enforced rule")
	}
}

func TestSuccessfulPushRetiresPreviousBudgetCleanup(t *testing.T) {
	stream, push := usageStream(t, "share", false)
	c := stream.core
	c.budgetCleanedGrant = push.GrantID
	if ack, err := stream.apply(t.Context(), push); err != nil || !ack.OK {
		t.Fatal(ack, err)
	}
	if err := c.cleanup(stream.d, false); err != nil {
		t.Fatal(err)
	}
	c.connectionState, c.lastError = "disconnected", errVerdict.Error()
	s := c.snapshot(nil)
	if !s.OfflineWiped || s.Grant.GrantID != push.GrantID || s.budgetStopReason() != "" || s.LastError != errVerdict.Error() {
		t.Fatal("previous cleanup attributed to a later stop", s.OfflineWiped, s.budgetStopReason(), s.LastError)
	}
}

func TestBudgetWaitRecovery(t *testing.T) {
	for _, tc := range []string{"refill", "spent", "unavailable", "missed_wipe", "stop", "changed_login", "expired_cycle", "unrelated_pool", "late_usage", "different_access", "canceled_while_offline", "new_period_before_first_state"} {
		t.Run(tc, func(t *testing.T) {
			interrupted := tc == "unavailable" || tc == "missed_wipe"
			c, h := newTestCore(t)
			auth := filepath.Join(h, "auth.json")
			writeTestFile(t, auth, personalLogin)
			var phase, streams, acknowledgements atomic.Int32
			resetAt := time.Now().Add(time.Hour).Unix()
			pending := func() []budgetCleanup {
				if phase.Load() > 0 && acknowledgements.Load() == 0 {
					return []budgetCleanup{{ID: "task", GrantID: "g", DeviceSeq: 4}}
				}
				return nil
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/agent/v1/state":
					stage := phase.Load()
					if tc == "new_period_before_first_state" && stage == 0 {
						// Nothing is known about the old period when the wipe comes.
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if tc == "new_period_before_first_state" && stage == 1 {
						// The first answer after the wipe already shows the next period.
						// The server ended the consent together with the old one.
						resetAt := resetAt + 604800
						_ = json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "grants": []any{}, "tenantAccessMode": "pool_managed", "budgetCleanup": pending(),
							"budgets": []RemoteBudget{{ID: "rule", Scope: "pool", Name: "演示池", Managed: true, State: "enforce", Mode: "tokens", Period: "week", Used: 60, Remaining: 40, Limit: 100, Status: "waiting", ResetAt: resetAt}}})
						return
					}
					b := RemoteBudget{ID: "rule", Scope: "pool", Name: "演示池", Managed: true, State: "enforce", Mode: "tokens", Period: "week", Used: 60, Remaining: 40, Limit: 100, Status: "ok", ResetAt: resetAt}
					if stage == 1 {
						b.Status = "waiting"
					}
					if stage != 0 && tc == "spent" || stage == 2 && tc == "late_usage" {
						b.Remaining, b.Used, b.Status, b.Warning = 0, 100, "exhausted", 100
					}
					if stage == 2 && tc == "unrelated_pool" {
						b.ID = "another"
					}
					if stage == 2 && (tc == "expired_cycle" || tc == "new_period_before_first_state") {
						b.ResetAt += 604800
					}
					state := map[string]any{"deviceId": "dev", "grants": []any{}, "tenantAccessMode": "pool_managed", "budgets": []RemoteBudget{b}}
					if interrupted {
						b.Status, b.Managed = "ok", false
						state["tenantAccessMode"], state["budgets"] = "pool_free", []RemoteBudget{b}
					}
					if stage == 2 && tc != "canceled_while_offline" && tc != "new_period_before_first_state" {
						state["budgetResumeId"] = "rule"
					}
					if stage == 2 && tc == "different_access" {
						state["tenantAccessMode"] = "direct"
					}
					if tasks := pending(); tasks != nil {
						state["budgetCleanup"] = tasks
					}
					_ = json.NewEncoder(w).Encode(state)
					return
				case "/agent/v1/budget-cleanup":
					var ack budgetCleanup
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&ack) != nil || ack.ID != "task" || ack.GrantID != "g" || ack.Status != "clean" || ack.DeviceSeq != 4 {
						t.Errorf("wrong receipt %+v", ack)
					}
					if _, err := os.Stat(filepath.Join(h, managedMarkerFile)); !os.IsNotExist(err) {
						t.Error("acknowledged before local cleanup")
					}
					acknowledgements.Add(1)
					w.WriteHeader(200)
					return
				case "/agent/v1/stop":
					w.WriteHeader(200)
					return
				case "/agent/v2/stream":
				default:
					w.WriteHeader(404)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				n := streams.Add(1)
				g, a, seq := "g", "a", int64(3)
				if n > 1 {
					g, a, seq = "next", "y", 5
				}
				if n > 2 || n == 2 && tc != "refill" && tc != "missed_wipe" {
					t.Errorf("unexpected automatic connection %d", n)
					return
				}
				ctx := r.Context()
				for {
					var q hub.AgentMessage
					if wsjson.Read(ctx, conn, &q) != nil {
						return
					}
					reply := map[string]any{"type": "verify_result", "decision": "active", "reqId": q.ReqID, "grantId": g, "mode": "share", "accountId": a, "deviceSeq": seq, "deviceId": "dev", "tenantId": "ten", "generation": 7, "serverTime": time.Now().Format(time.RFC3339), "endsAt": ""}
					if n == 2 && tc == "missed_wipe" {
						// The client asks what the error means.
						reply["grantId"], reply["accountId"], reply["decision"] = "g", "a", "revoked"
						_ = wsjson.Write(ctx, conn, reply)
						continue
					}
					switch q.Type {
					case "verify", "allocate":
						if !q.BudgetCapable || n == 1 && q.BudgetResumeID != "" || n == 2 && q.BudgetResumeID != "rule" {
							t.Errorf("missing capability or wrong rule on %s: %+v", q.Type, q)
						}
						if n == 2 && q.Type == "verify" {
							if q.Intent != "interactive" || q.GrantID != "" {
								t.Error("recovery must verify a fresh target")
							}
							reply["decision"] = "none"
						}
						_ = wsjson.Write(ctx, conn, reply)
					case "activate":
						reply["type"], reply["connId"] = "activated", n
						_ = wsjson.Write(ctx, conn, reply)
						_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "token_push", GrantID: g, AccountID: a, Mode: "share", DeviceSeq: seq, Generation: 7, AccessToken: "cloud"})
					case "ack":
						if n == 1 && phase.CompareAndSwap(0, 1) {
							reason := "budget_wait"
							if tc == "spent" {
								reason = "budget_exhausted"
							} else if tc == "unavailable" {
								reason = "budget_unavailable"
							} else if tc == "missed_wipe" {
								_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "error"})
								continue
							}
							_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "wipe", GrantID: g, AccountID: a, DeviceSeq: 4, Reason: reason, ReqID: "rule"})
						}
					}
				}
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			l := emptyLife()
			l.Intent = "auto"
			l.TargetGrant = &TargetGrant{srv.URL, "ten", "dev", "g", "share"}
			saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
			stop := startCore(t, c)
			defer stop()
			lifeWait(t, func() bool {
				s := c.Snapshot()
				return s.ConnectionState == "disconnected" && s.OfflineWiped && len(s.Budgets) == 1 && acknowledgements.Load() > 0 &&
					(!interrupted || s.CloudListHint != "")
			})
			s := c.Snapshot()
			wantFile(t, auth, personalLogin)
			if s.Lifecycle.WaitingForAccount != (tc != "spent" && !interrupted) {
				t.Fatalf("unexpected wait flag: %+v", s.Lifecycle)
			}
			if interrupted {
				code, text := "budget_unavailable", "用量或额度未通过核验"
				if tc == "missed_wipe" {
					code, text = "budget_check", "额度检查"
				}
				if s.View.StatusText != "已暂停" || len(s.View.Notices) != 1 || !strings.Contains(s.View.Notices[0].Text, text) ||
					!strings.Contains(s.CloudListHint, "分配授权") || s.View.Budgets[0].Balance != "剩余 40" || streams.Load() != map[bool]int32{false: 1, true: 2}[tc == "missed_wipe"] {
					t.Fatalf("unexpected stop: %+v %q", s.View, s.CloudListHint)
				}
				diag := lifeCall(t, c, "export_diagnostics", "").(map[string]any)
				if diag["budgetStopReason"] != code {
					t.Fatalf("wrong diagnostic reason %v", diag["budgetStopReason"])
				}
				return
			}
			if tc == "spent" {
				if s.View.Budgets[0].Balance != "额度已用尽" {
					t.Fatal(s.View.Budgets)
				}
				return
			}
			if s.View.Budgets[0].Balance != "剩余 40" || s.View.PrimaryActions[0].ID != "stop_hosting" {
				t.Fatal(s.View.Budgets, s.View.PrimaryActions)
			}
			// The wait can begin before the first state response. It belongs to a
			// period only once that response was seen while disconnected.
			lifeWait(t, func() bool {
				c.lifeMu.Lock()
				defer c.lifeMu.Unlock()
				return c.life.BudgetWait != nil && c.life.BudgetWait.ResetAt != 0
			})
			if tc == "stop" {
				lifeCall(t, c, "stop_hosting", "")
			}
			if tc == "changed_login" {
				writeTestFile(t, auth, string(personalAuthJSON(t, "other@test.invalid", "other", "new", "rt")))
			}
			phase.Store(2)
			c.triggerGrantsRefresh()
			if tc == "refill" {
				lifeWait(t, func() bool {
					s := c.Snapshot()
					return s.ActiveAccount.Source == "cloud" && s.ActiveAccount.ID == "next" && !s.Lifecycle.WaitingForAccount
				})
				if c.Snapshot().Budgets[0].Remaining != 40 || streams.Load() != 2 {
					t.Fatal("replacement must not reset balance")
				}
			} else {
				lifeWait(t, func() bool {
					s := c.Snapshot()
					return len(s.Budgets) > 0 && s.Budgets[0].Status != "waiting" && !s.Lifecycle.WaitingForAccount
				})
				if tc == "changed_login" {
					if bytes, err := os.ReadFile(auth); err != nil || !strings.Contains(string(bytes), "new") {
						t.Error("new personal login must not be changed")
					}
				} else {
					wantFile(t, auth, personalLogin)
				}
				if streams.Load() != 1 {
					t.Fatal("unexpected second stream")
				}
			}
		})
	}
}

// The run writes its final state when it returns, but its own "online"
// event can still be queued for the event pump. Delivered late, it showed a
// connection that was gone, and a budget wait only resumes while disconnected.
func TestLateConnectionEventAfterRunExit(t *testing.T) {
	c, h := newTestCore(t)
	writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v1/state":
			_ = json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "grants": []any{}})
			return
		case "/agent/v2/stream":
		default:
			w.WriteHeader(404)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		for {
			var q hub.AgentMessage
			if wsjson.Read(ctx, conn, &q) != nil {
				return
			}
			reply := map[string]any{"type": "verify_result", "decision": "active", "reqId": q.ReqID, "grantId": "g", "mode": "share", "accountId": "a", "deviceSeq": 3, "deviceId": "dev", "tenantId": "ten", "generation": 7, "serverTime": time.Now().Format(time.RFC3339), "endsAt": ""}
			switch q.Type {
			case "verify", "allocate":
				_ = wsjson.Write(ctx, conn, reply)
			case "activate":
				reply["type"], reply["connId"] = "activated", 1
				_ = wsjson.Write(ctx, conn, reply)
				_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "token_push", GrantID: "g", AccountID: "a", Mode: "share", DeviceSeq: 3, Generation: 7, AccessToken: "cloud"})
			case "ack":
				_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "wipe", GrantID: "g", AccountID: "a", DeviceSeq: 4, Reason: "budget_wait", ReqID: "rule"})
			}
		}
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	l := emptyLife()
	l.Intent = "auto"
	l.TargetGrant = &TargetGrant{srv.URL, "ten", "dev", "g", "share"}
	saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
	stop := startCore(t, c)
	defer stop()
	lifeWait(t, func() bool {
		s := c.Snapshot()
		return s.ConnectionState == "disconnected" && s.OfflineWiped
	})
	before := c.Snapshot()
	if before.LastError == "" {
		t.Fatal("the stopped run left no reason")
	}

	// The pump handles events in order, so the marker proves the late
	// event was handled before the state is read again.
	handled := make(chan struct{})
	c.subMu.Lock()
	c.subSeq++
	id := c.subSeq
	c.sinks[id] = func(event string, _ any) {
		if event == "test_marker" {
			close(handled)
		}
	}
	c.subMu.Unlock()
	defer func() { c.subMu.Lock(); delete(c.sinks, id); c.subMu.Unlock() }()
	c.mu.Lock()
	gen, run := c.identityGen, c.daemonRun
	c.mu.Unlock()
	c.enqueueEvent(gen, run, DaemonEvent{Kind: "connection", State: "online", Detail: "late one"})
	c.enqueueEvent(gen, run, DaemonEvent{Kind: "test_marker"})
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("event pump stalled")
	}
	if s := c.Snapshot(); s.ConnectionState != "disconnected" || s.LastError != before.LastError {
		t.Fatalf("late event replaced the final state: %q %q", s.ConnectionState, s.LastError)
	}
	if text := ProcessLog(c.stateDir, "agent").Tail(4000); !strings.Contains(text, "late online late one") {
		t.Fatalf("not in the log:\n%s", text)
	}
}

// An event belongs to the stream that sent it, whatever has begun or ended since.
func TestConnectionEventsBelongToTheirStream(t *testing.T) {
	c, _ := newTestCore(t)
	c.daemonRun, c.daemonOver = 3, 2
	for _, e := range []struct {
		run   uint64
		state string
		want  string
	}{{3, "online", "online"}, {2, "reconnecting", "online"}, {1, "reconnecting", "online"}, {3, "reconnecting", "reconnecting"}} {
		c.handleDaemonEvent(c.identityGen, e.run, DaemonEvent{Kind: "connection", State: e.state})
		if got := c.Snapshot().ConnectionState; got != e.want {
			t.Fatalf("stream %d says %s: %s", e.run, e.state, got)
		}
	}
	c.daemonOver, c.connectionState = 3, "disconnected"
	c.handleDaemonEvent(c.identityGen, 3, DaemonEvent{Kind: "connection", State: "online"})
	if got := c.Snapshot().ConnectionState; got != "disconnected" {
		t.Fatal("a stream that is over is", got)
	}
	// What is no news about the connection still counts.
	c.handleDaemonEvent(c.identityGen, 3, DaemonEvent{Kind: "revoked", Detail: "gone"})
	if got := c.Snapshot().ConnectionState; got != "revoked" {
		t.Fatal(got)
	}
}

func TestBudgetCleanupNeverWipesReplacement(t *testing.T) {
	s, m := usageStream(t, "share", false)
	if ack, err := s.apply(t.Context(), m); err != nil || !ack.OK {
		t.Fatal(ack, err)
	}
	c := s.core
	task := budgetCleanup{ID: "task", GrantID: m.GrantID, DeviceSeq: m.DeviceSeq + 1}
	if got := c.budgetCleanupStatus(task, s.d); got != "" {
		t.Fatalf("premature receipt %q for installed grant", got)
	}
	task.GrantID, task.DeviceSeq = "retired", m.DeviceSeq-1
	for range 2 {
		if got := c.budgetCleanupStatus(task, s.d); got != "clean" {
			t.Fatalf("retired grant got %q", got)
		}
	}
	h := c.cfg.CodexHomes[0]
	c.life.Conflicts[h] = HomeConflict{Path: h, Reason: changedLogin}
	if got := c.budgetCleanupStatus(task, s.d); got != "conflict" {
		t.Fatalf("unresolved conflict got %q", got)
	}
	for _, dir := range c.cfg.CodexHomes {
		if !usageOwnershipProbe(dir, c.usageEvidence).Owned {
			t.Fatal("cleanup receipt modified replacement login")
		}
	}
}

func TestBudgetViewRedactionAndFormats(t *testing.T) {
	var state RemoteDeviceState
	if err := json.Unmarshal([]byte(`{"budgets":[{"id":"rule","name":"我的额度","mode":"plan","period":"week","plan":"pro100","basisPoints":2500,"state":"enforce","limit":10000,"remaining":2500,"used":7500,"resetAt":1704067200,"targetId":"private-id","status":"ok"},{"state":"observe","status":"pending"},{"state":"off"}],"budgetCleanup":[{"id":"private-task"}]}`), &state); err != nil {
		t.Fatal(err)
	}
	s := LocalSnapshot{Enrolled: true, Budgets: state.Budgets}
	s.View = BuildSnapshotView(s, time.Now())
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "private-") || len(s.View.Budgets) != 2 {
		t.Fatalf("unknown metadata or disabled budget exposed: %s", string(b))
	}
	r := s.View.Budgets[0]
	if r.Percent != 75 || r.Balance != "剩余 25.0%" || !strings.Contains(r.Detail, "Pro 100 × 25%") || !strings.Contains(r.Detail, "7,500 / 10,000") || !strings.Contains(r.Footnote, "08:00") || s.View.Budgets[1].Percent != -1 {
		t.Fatal(s.View.Budgets)
	}
}

func TestBudgetManualRequestWaitsWithoutApprovalOrImplicitConsent(t *testing.T) {
	c, _ := newTestCore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v1/swap-request":
			_, _ = w.Write([]byte(`{"status":"waiting","autoSwapped":false}`))
		case "/agent/v1/state":
			_, _ = w.Write([]byte(`{"deviceId":"dev","grants":[],"tenantAccessMode":"pool_managed","canRequestSwap":true,"budgets":[{"id":"rule","managed":true,"scope":"pool","state":"enforce","status":"waiting","period":"week","limit":100,"used":60,"remaining":40,"waitMessage":"当前账号用量窗口已用尽","nextCheckAt":1704067200}]}`))
		case "/agent/v2/stream":
			t.Error("viewing a wait is not consent to activate")
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	stop := startCore(t, c)
	defer stop()
	result, err := c.handleRequestSwap(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res := result.(SwapIPCResult)
	if res.Status != "waiting" || !strings.Contains(res.Message, "等待") || strings.Contains(res.Message, "审批") || res.Snapshot.Lifecycle.WaitingForAccount || res.Snapshot.PendingSwap || res.Snapshot.View.SwapControl.State != "hidden" || len(res.Snapshot.View.Budgets) != 1 {
		t.Fatalf("wrong wait state: %q %+v", res.Message, res.Snapshot.View)
	}
	row := res.Snapshot.View.Budgets[0]
	if !strings.Contains(row.Detail, "当前账号用量窗口已用尽，等待可用账号") || !strings.Contains(row.Footnote, "08:00 再次复核") || row.Balance != "剩余 40" {
		t.Fatal(row)
	}
}

func TestBudgetRadarView(t *testing.T) {
	rows := budgetViews(LocalSnapshot{Enrolled: true, Budgets: []RemoteBudget{{Mode: "plan", Plan: "pro100", Source: "codexradar", BasisPoints: 2500, Period: "week", State: "enforce", Limit: 263250000, Used: 5000000, Remaining: 258250000, Status: "ok"}}})
	if len(rows) != 1 || !strings.Contains(rows[0].Detail, "CodexRadar API 等值已用 US$5.00 / US$263.25") {
		t.Fatal(rows)
	}
}
