package server

import (
	"bufio"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Run by web/tests/administrators.browser.mjs. No scheduler or external
// services. Advancing the test clock exercises the real freshness checks.
func TestConsoleBrowserFixture(t *testing.T) {
	if os.Getenv("ACCTS_CONSOLE_FIXTURE") != "1" {
		t.Skip("browser fixture")
	}
	f := newGatewayFixture(t, nil)
	// Plain inventory metadata only, without any usable login material.
	db, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, query := range []string{
		"UPDATE tenants SET name='江月',username='jiangyue' WHERE name='Gateway'",
		"UPDATE devices SET name='办公室电脑'",
		"INSERT INTO pools(id,name,created_at) VALUES('example','设计组',1)",
		"INSERT INTO accounts(id,label,enc_tokens,created_at,updated_at) VALUES('sample','演示',x'00',1,1)",
		"INSERT INTO pool_accounts(pool_id,account_id) VALUES('example','sample')",
		"INSERT INTO tenant_pools(tenant_id,pool_id) SELECT id,'example' FROM tenants WHERE username='jiangyue'",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	for _, email := range []string{"studio@example.test", "office@example.test"} {
		id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: strings.Replace(fakeProfile, "example@example.test", email, 1), ValidDays: 28}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: email, PlanType: "plus", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(240 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "fake", RefreshToken: "fake-" + id, ChatGPTAccountID: id}, SourceKind: "login", Actor: "test"}); err != nil {
			t.Fatal(err)
		}
		a, err := f.store.Exclusive(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.SaveExclusiveQuota(a, "plus", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryUsedPercent: 24, PrimaryWindowSeconds: 18000,
			HasSecondaryWindow: true, SecondaryUsedPercent: 41, SecondaryWindowSeconds: 604800}, "", false); err != nil {
			t.Fatal(err)
		}
	}
	var offset atomic.Int64
	f.store.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load()) * time.Second) })
	server := httptest.NewServer(f.Handler())
	defer server.Close()
	fmt.Println("LISTEN", server.URL)
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		if input.Text() == "advance" {
			offset.Add(601)
		}
		fmt.Println("CLOCK", f.store.Now().Unix())
	}
}
