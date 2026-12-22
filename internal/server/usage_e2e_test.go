package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestUsageEndToEndAgentToWebAPI(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	db := rawDB(t, e.dbPath)

	accID, _, _, err := e.store.UpsertAccount(store.AccountUpsertInput{
		Label:            "Internal-Admin-Secret-Label",
		Email:            "team-e2e@example.com",
		ChatGPTAccountID: "cg_acct_e2e",
		ChatGPTUserID:    "cg_user_e2e",
		PlanType:         "team",
		DispatchMode:     store.GrantShare,
		MaxShared:        5,
		Bundle:           vault.TokenBundle{AccessToken: "at-e2e", RefreshToken: "rt-e2e", ChatGPTAccountID: "cg_acct_e2e"},
		Actor:            "platform",
	})
	if err != nil {
		t.Fatal(err)
	}

	devA := e.primary()
	devB := e.addDevice(t, e.tenant, "dev-b")
	grantA := e.shareGrant(t, accID, devA.dev.ID)
	grantB := e.shareGrant(t, accID, devB.dev.ID)
	pinLastSeen(t, db, devA.dev.ID, devB.dev.ID)

	startRuntime := func(t *testing.T, dev usageDevice, grant store.Grant) (string, string, *agentusage.Runtime) {
		t.Helper()
		stateDir := t.TempDir()
		codexHome := t.TempDir()
		sessionsDir := filepath.Join(codexHome, "sessions", "2026", "12", "21")
		if err := os.MkdirAll(sessionsDir, 0700); err != nil {
			t.Fatal(err)
		}
		ev := agentusage.Evidence{
			RunID:            "run-" + dev.dev.ID,
			Revision:         1,
			Epoch:            1,
			DeviceSeq:        1,
			ServerURL:        e.agent.URL,
			TenantID:         e.tenant,
			DeviceID:         dev.dev.ID,
			GrantID:          grant.ID,
			AccountID:        accID,
			ChatGPTAccountID: "cg_acct_e2e",
			ChatGPTUserID:    "cg_user_e2e",
			Mode:             store.GrantShare,
			Active:           true,
			StartedAt:        time.Now().Add(-time.Second),
			DeadlineWall:     time.Now().Add(2 * time.Minute),
			DeadlineMono:     time.Now().Add(2 * time.Minute),
			Homes:            []string{codexHome},
		}
		rt := agentusage.New(agentusage.Config{
			StateDir:         stateDir,
			CollectorVersion: "0.3.0-e2e",
			Probe: func(home string, cur agentusage.Evidence) agentusage.ProbeResult {
				return agentusage.ProbeResult{
					Owned:            true,
					GrantID:          cur.GrantID,
					AccountID:        cur.AccountID,
					ChatGPTAccountID: cur.ChatGPTAccountID,
					ChatGPTUserID:    cur.ChatGPTUserID,
					Mode:             cur.Mode,
				}
			},
			HTTPProvider: func() agentusage.HTTPClientSnapshot {
				// Clone transport-sharing client so Runtime's CloseIdleConnections doesn't interfere with tests.
				hc := &http.Client{Transport: dev.client.Transport, Timeout: 5 * time.Second}
				return agentusage.HTTPClientSnapshot{
					Client:    hc,
					ServerURL: e.agent.URL,
					TenantID:  e.tenant,
					DeviceID:  dev.dev.ID,
					OK:        true,
				}
			},
			// A stall of twice this interval ends the confirmed time span, and
			// usage logged in between is left out on purpose.
			ProbeInterval:  5 * time.Second,
			ScanInterval:   100 * time.Millisecond,
			UploadInterval: 50 * time.Millisecond,
			StatusInterval: 100 * time.Millisecond,
			ConfigInterval: 100 * time.Millisecond,
		})
		rt.PublishEvidence(ev)
		ctx, cancel := context.WithCancel(t.Context())
		rt.Start(ctx)
		t.Cleanup(func() {
			rt.Stop()
			cancel()
			<-rt.Done()
		})
		// Wait for initial probe + baseline to initialize before writing live session lines.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if st := rt.Snapshot(); st.State == usage.StateActive {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		return stateDir, sessionsDir, rt
	}

	_, sessionsA, _ := startRuntime(t, devA, grantA)
	_, sessionsB, _ := startRuntime(t, devB, grantB)

	// Write a managed rollout (with 4 MiB giant prompt/image line + token_usage_record + duplicate token_count)
	// and a mismatched personal rollout that must NEVER be uploaded.
	now := time.Now().UTC()
	tsMeta := now.Format(time.RFC3339Nano)
	tsEvent := now.Format(time.RFC3339Nano)
	giantPad := strings.Repeat("A", 4<<20)
	managedRollout := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"thr_e2e_1","creator_account_id":"cg_acct_e2e","creator_user_id":"cg_user_e2e","originator":"codex_cli_rs","cli_version":"0.179.0"}}`, tsMeta),
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"model":"openai/gpt-5.4-2026-04-01","service_tier":"default"}}`, tsMeta),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"text":"TOP_SECRET_PROMPT_PAYLOAD_%s"}}`, tsEvent, giantPad),
		fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"response_id":"resp_e2e_1","thread_id":"thr_e2e_1","usage":{"input_tokens":1200,"cached_input_tokens":400,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1500}}}`, tsEvent),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"cached_input_tokens":400,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1500},"last_token_usage":{"input_tokens":1200,"cached_input_tokens":400,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1500}}}}`, tsEvent),
	}, "\n") + "\n"

	personalRollout := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"thr_personal_1","creator_account_id":"cg_personal_other","creator_user_id":"cg_user_other","originator":"codex_cli_rs","cli_version":"0.179.0"}}`, tsMeta),
		fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"response_id":"resp_personal_999","thread_id":"thr_personal_1","usage":{"input_tokens":99999,"output_tokens":88888,"total_tokens":188887}}}`, tsEvent),
	}, "\n") + "\n"

	if err := os.WriteFile(filepath.Join(sessionsA, "rollout-2026-12-21T01-00-00-thr_e2e_1.jsonl"), []byte(managedRollout), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsA, "rollout-2026-12-21T01-00-01-thr_personal_1.jsonl"), []byte(personalRollout), 0600); err != nil {
		t.Fatal(err)
	}

	// Wait until devA uploads and summary reflects 1500 tokens.
	waitSummaryTotal := func(want float64, wantConflicts float64) map[string]any {
		deadline := time.Now().Add(30 * time.Second)
		var last map[string]any
		for time.Now().Before(deadline) {
			last = e.web(t, "admin-session", http.MethodGet, "/api/usage/summary?tz=Asia/Shanghai", http.StatusOK)
			formal := totals(t, last, "formal")
			if formal["observedTotal"].(float64) == want && last["conflictEvents"].(float64) == wantConflicts {
				return last
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for summary total=%v conflicts=%v; got %v", want, wantConflicts, last)
		return nil
	}

	sumA := waitSummaryTotal(1500, 0)
	formalA := totals(t, sumA, "formal")
	if formalA["input"].(float64) != 1200 || formalA["nonCachedInput"].(float64) != 800 ||
		formalA["cachedInput"].(float64) != 400 || formalA["output"].(float64) != 300 ||
		formalA["reasoningOutput"].(float64) != 100 || formalA["eventCount"].(float64) != 1 {
		t.Fatalf("unexpected formal totals after devA upload: %v", formalA)
	}

	// Simulate synced Codex rollout file appearing on devB -> cross-device conflict must keep total 1x and move bucket to _conflict.
	if err := os.WriteFile(filepath.Join(sessionsB, "rollout-2026-12-21T01-00-00-thr_e2e_1.jsonl"), []byte(managedRollout), 0600); err != nil {
		t.Fatal(err)
	}
	waitSummaryTotal(1500, 1)

	// Verify model breakdown normalized "openai/gpt-5.4-2026-04-01" -> "gpt-5.4".
	byModel := e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown?by=model", http.StatusOK)
	modelRows := byModel["rows"].([]any)
	if len(modelRows) != 1 || modelRows[0].(map[string]any)["key"] != "gpt-5.4" {
		t.Fatalf("unexpected model breakdown: %v", modelRows)
	}

	// Verify device breakdown migrated to _conflict cleanly with 1x total.
	byDev := e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown?by=device", http.StatusOK)
	devRows := byDev["rows"].([]any)
	if len(devRows) != 1 || devRows[0].(map[string]any)["key"] != usage.ConflictDeviceID || devRows[0].(map[string]any)["conflict"] != true {
		t.Fatalf("expected single _conflict row after cross-device sync, got %v", devRows)
	}

	// A direct grant alone does not put the account in the visible list.
	tSess := e.tenantSession(t, e.tenant)
	tAcc := e.web(t, tSess, http.MethodGet, "/api/usage/breakdown?by=account", http.StatusOK)
	rawTenantJSON, _ := json.Marshal(tAcc)
	if bytes.Contains(rawTenantJSON, []byte("Internal-Admin-Secret-Label")) {
		t.Fatalf("admin internal label leaked to tenant breakdown: %s", rawTenantJSON)
	}
	if bytes.Contains(rawTenantJSON, []byte("team-e2e@example.com")) || !bytes.Contains(rawTenantJSON, []byte(removedAccountLabel(e.tenant, accID))) {
		t.Fatalf("expected anonymous history in tenant breakdown: %s", rawTenantJSON)
	}

	// Verify usage channel NEVER touched devices.last_seen_at.
	assertLastSeenPinned(t, db, devA.dev.ID, devB.dev.ID)

	// Verify zero prompt or raw response_id leakage in server usage.db file.
	usageDBBytes, err := os.ReadFile(filepath.Join(filepath.Dir(e.dbPath), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"TOP_SECRET_PROMPT_PAYLOAD", "resp_e2e_1", "resp_personal_999", "Internal-Admin-Secret-Label"} {
		if bytes.Contains(usageDBBytes, []byte(secret)) {
			t.Fatalf("forbidden data %q found in server usage.db", secret)
		}
	}
}
