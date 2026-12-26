package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestAdminKeyPermissions(t *testing.T) {
	t.Setenv("ACCTS_ADMIN_KEY", "")
	dir := t.TempDir()
	key, err := loadOrCreateAdminKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The server currently requires POSIX permissions, even on Windows.
	if runtime.GOOS == "windows" {
		if _, err := loadOrCreateAdminKey(dir); err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("expected POSIX permission rejection: %v", err)
		}
		return
	}
	if same, err := loadOrCreateAdminKey(dir); err != nil || same != key {
		t.Fatal("admin key was not preserved")
	}
	if err := os.Chmod(filepath.Join(dir, "admin.key"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateAdminKey(dir); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("insecure key accepted: %v", err)
	}
}

func TestServerStartupFailures(t *testing.T) {
	// Exercise the actual exit code and teardown in a separate process.
	if os.Getenv("ACCTS_TEST_SERVER_CHILD") == "1" {
		flag.CommandLine = flag.NewFlagSet("accts-server", flag.ExitOnError)
		os.Args = append([]string{"accts-server", "-data", os.Getenv("ACCTS_TEST_DIR"), "-listen", os.Getenv("ACCTS_TEST_ADDR"), "-agent-listen", "127.0.0.1:0"},
			strings.Fields(os.Getenv("ACCTS_TEST_ARGS"))...)
		if arg := os.Getenv("ACCTS_TEST_ARG"); arg != "" {
			os.Args = append(os.Args, arg)
		}
		if os.Getenv("ACCTS_TEST_SETTINGS") != "" {
			newServer = func(_ *store.Store, _ *oauth.Client, _ *scheduler.Coordinator, _ *hub.Hub, cfg server.Config) *server.Server {
				fmt.Println("contact grace", cfg.ContactGrace)
				os.Exit(0)
				return nil
			}
		}
		main()
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACCTS_MASTER_KEY", "")
	t.Setenv("ACCTS_ADMIN_KEY", "")
	t.Setenv("ACCTS_TEST_DIR", dir)
	t.Setenv("ACCTS_TEST_ADDR", listener.Addr().String())
	t.Setenv("ACCTS_TEST_SERVER_CHILD", "1")
	fail := func(want string, also ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerStartupFailures$")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), want) {
			t.Fatalf("expected exit 1 with %q, got %v %s", want, err, out)
		}
		for _, w := range also {
			if !strings.Contains(string(out), w) {
				t.Fatalf("expected output to contain %q, got %s", w, out)
			}
		}
	}
	for _, name := range []string{"-refresh-lead", "-lease-offline-timeout"} {
		for _, d := range []string{"0", "-1s", "1500ms"} {
			t.Setenv("ACCTS_TEST_ARG", name+"="+d)
			fail(name, "正整数秒")
		}
	}
	for _, d := range []string{"0", "1m59s", "24h1s", "150500ms"} {
		t.Setenv("ACCTS_TEST_ARG", "-contact-grace="+d)
		fail("-contact-grace")
	}
	t.Setenv("ACCTS_TEST_ARG", "-version")
	if out, err := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServerStartupFailures$").CombinedOutput(); err != nil || !strings.Contains(string(out), "revision=") {
		t.Fatalf("version: %s %v", out, err)
	}
	for _, arg := range []string{"-listen=bad", "-listen=127.0.0.1:70000", "-listen=127.0.0.1:"} {
		t.Setenv("ACCTS_TEST_ARG", arg)
		fail(strings.Split(arg, "=")[0])
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("unexpected startup writes: %v %v", files, err)
	}
	t.Setenv("ACCTS_TEST_ARG", "false")
	fail("位置参数")
	t.Setenv("ACCTS_TEST_ARG", "")
	if runtime.GOOS == "windows" {
		fail("0700")
		return
	}
	fail("listen tcp", "没有配置观测入口 (ACCTS_EGRESS_V4)，出口 IP 没有在记录")
	// The usage ledger lives in its own database next to accts.db.
	if _, err := os.Stat(filepath.Join(dir, "usage.db")); err != nil {
		t.Fatalf("usage.db was not created: %v", err)
	}
	// A corrupt usage.db degrades usage statistics but never blocks startup:
	// the server still gets as far as binding its listener.
	usagePath := filepath.Join(dir, "usage.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(usagePath + suffix)
	}
	if err := os.WriteFile(usagePath, []byte(strings.Repeat("not a sqlite database ", 512)), 0600); err != nil {
		t.Fatal(err)
	}
	fail("listen tcp", "用量库初始化失败")

	// Exit address observation: mistakes in the flags stop the start, a
	// damaged database does not. Without entries nothing is created.
	egressPath := filepath.Join(dir, "egress.db")
	if _, err := os.Stat(egressPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("egress.db without any entry: %v", err)
	}
	t.Setenv("ACCTS_TEST_ARGS", "-egress-v4 http://v4.accts.test")
	fail("IPv4: 观测入口必须为 https://")
	t.Setenv("ACCTS_TEST_ARGS", "-egress-v4 https://v4.accts.test -egress-source-header X-Exit")
	fail("必须同时指定")
	t.Setenv("ACCTS_EGRESS_ENABLED", "false") // the switch of 0.6 is gone
	t.Setenv("ACCTS_PUBLIC_URL", "https://accts.test")
	t.Setenv("ACCTS_TEST_ARGS", "-agent-public-url https://old.accts.test:8788 -egress-v4 https://v4.accts.test -egress-v6 https://exit.accts.test -egress-source-header X-Exit -egress-trusted-proxies 127.0.0.1")
	fail("listen tcp", "尚未安装地区库", "将忽略 IPv6 观测入口 https://exit.accts.test")
	if info, err := os.Stat(egressPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("egress.db was not created privately: %v %v", info, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(egressPath + suffix)
	}
	if err := os.WriteFile(egressPath, []byte(strings.Repeat("not a sqlite database ", 512)), 0600); err != nil {
		t.Fatal(err)
	}
	fail("listen tcp", "出口观测库初始化失败")
	t.Setenv("ACCTS_TEST_ARGS", "")
	keyPath := filepath.Join(dir, "master.key")
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	fail("master key missing")
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing database key silently replaced")
	}
}

// The limit that the administrator sets has to arrive where it counts.
func TestContactGraceReachesTheServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the server requires POSIX permissions")
	}
	for arg, want := range map[string]string{"": "30m0s", "-contact-grace=2m": "2m0s", "-contact-grace=1h": "1h0m0s"} {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"ACCTS_MASTER_KEY": "", "ACCTS_ADMIN_KEY": "", "ACCTS_TEST_DIR": dir, "ACCTS_TEST_ADDR": "127.0.0.1:0", "ACCTS_TEST_SERVER_CHILD": "1", "ACCTS_TEST_SETTINGS": "1", "ACCTS_TEST_ARG": arg} {
			t.Setenv(k, v)
		}
		out, err := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServerStartupFailures$").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "contact grace "+want+"\n") {
			t.Fatalf("%q: want %s, got %v %s", arg, want, err, out)
		}
	}
}

// The region file is replaced while the server runs, so installing it is a
// separate call that touches nothing else.
func TestInstallRegionFile(t *testing.T) {
	if os.Getenv("ACCTS_TEST_INSTALL_CHILD") == "1" {
		flag.CommandLine = flag.NewFlagSet("accts-server", flag.ExitOnError)
		os.Args = append([]string{"accts-server"}, strings.Split(os.Getenv("ACCTS_TEST_ARGS"), "\n")...)
		main()
		return
	}
	t.Setenv("ACCTS_TEST_INSTALL_CHILD", "1")
	dir := t.TempDir()
	src := filepath.Join(dir, "download.mmdb")
	us := testutil.MMDBPlace{Country: testutil.NamesZH("美国", "United States")}
	if err := os.WriteFile(src, testutil.BuildMMDB(testutil.MMDBFile{Records: map[string]testutil.MMDBPlace{"8.8.8.0/24": us, "2001:4860:4860::/48": us}}), 0600); err != nil {
		t.Fatal(err)
	}
	install := func(src string) (string, error) {
		t.Setenv("ACCTS_TEST_ARGS", "-data\n"+filepath.Join(dir, "data")+"\n-egress-geo-install\n"+src)
		out, err := exec.Command(os.Args[0], "-test.run=^TestInstallRegionFile$").CombinedOutput()
		return string(out), err
	}
	if out, err := install(src); err != nil || !strings.Contains(out, "地区库已安装: ") {
		t.Fatalf("%v %s", err, out)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "data"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "geo" {
		t.Fatalf("data directory: %v %v", entries, err)
	}
	// The server refuses to start on a directory that others may enter.
	if info, err := os.Stat(filepath.Join(dir, "data")); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatalf("data directory: %v %v", info.Mode(), err)
	}
	if out, err := install(filepath.Join(dir, "missing")); err == nil || !strings.Contains(out, "地区库未更换") {
		t.Fatalf("missing file: %v %s", err, out)
	}
}

func TestResolveUsageEnabled(t *testing.T) {
	for _, c := range []struct {
		set, val bool
		env      string
		want     bool
		err      bool
	}{
		{false, true, "", true, false},
		{false, true, "0", false, false},
		{false, true, "false", false, false},
		{false, true, " OFF ", false, false},
		{false, true, "1", true, false},
		{false, true, "maybe", false, true},
		{true, true, "0", true, false},   // an explicit flag wins over the env
		{true, false, "1", false, false}, // in both directions
	} {
		got, err := resolveUsageEnabled(c.set, c.val, c.env)
		if (err != nil) != c.err || (err == nil && got != c.want) {
			t.Errorf("%+v: got %v, %v", c, got, err)
		}
	}
}

func TestEgressOptionsFromTheEnvironment(t *testing.T) {
	read := func(env map[string]string, args ...string) (egressOptions, string, error) {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		var o egressOptions
		fs.StringVar(&o.v4, "egress-v4", "", "")
		fs.StringVar(&o.header, "egress-source-header", "", "")
		install := fs.String("egress-geo-install", "", "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		err := egressEnv(fs, func(name string) string { return env[name] })
		return o, *install, err
	}
	env := map[string]string{"ACCTS_EGRESS_V4": " https://v4.accts.test ", "ACCTS_EGRESS_SOURCE_HEADER": "X-Exit", "ACCTS_EGRESS_ENABLED": "false", "ACCTS_EGRESS_GEO_INSTALL": "x"}
	if o, install, err := read(env); err != nil || o != (egressOptions{v4: "https://v4.accts.test", header: "X-Exit"}) || install != "" {
		t.Fatal(o, install, err)
	}
	if o, _, err := read(env, "-egress-v4="); err != nil || o.v4 != "" || o.header != "X-Exit" {
		t.Fatal("a flag does not win", o, err)
	}
	if o, _, err := read(nil); err != nil || o != (egressOptions{}) {
		t.Fatal(o, err)
	}
}

func TestQuotaSampleFrom(t *testing.T) {
	reset := time.Unix(1_900_000_000, 0).UTC()
	s := quotaSampleFrom("acc", 123, store.QuotaSnapshot{
		HasPrimaryWindow: true, PrimaryUsedPercent: 0, PrimaryWindowSeconds: 18000, PrimaryResetAt: reset.Format(time.RFC3339),
		// A missing secondary window carries zero values that must not become 0%.
		SecondaryUsedPercent: 0, SecondaryWindowSeconds: 0,
	})
	if s.AccountID != "acc" || s.SampledAt != 123 {
		t.Fatalf("identity: %+v", s)
	}
	if s.PrimaryPercent == nil || *s.PrimaryPercent != 0 || s.PrimaryWindowSeconds == nil || *s.PrimaryWindowSeconds != 18000 ||
		s.PrimaryResetAt == nil || *s.PrimaryResetAt != reset.Unix() {
		t.Fatalf("primary: %+v", s)
	}
	if s.SecondaryPercent != nil || s.SecondaryWindowSeconds != nil || s.SecondaryResetAt != nil {
		t.Fatalf("absent secondary window must stay nil: %+v", s)
	}
	s = quotaSampleFrom("acc", 1, store.QuotaSnapshot{HasSecondaryWindow: true, SecondaryUsedPercent: 42.5, SecondaryResetAt: "not-a-time"})
	if s.PrimaryPercent != nil || s.SecondaryPercent == nil || *s.SecondaryPercent != 42.5 || s.SecondaryResetAt != nil || s.SecondaryWindowSeconds != nil {
		t.Fatalf("secondary only: %+v", s)
	}
}

func TestOpenUsageStoreDegrades(t *testing.T) {
	keyCheck := func(inst string, ver int) ([]byte, error) { return []byte("check-" + inst), nil }
	dir := t.TempDir()
	// Healthy database opens.
	us, _ := openUsageStore(dir, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, true)
	if us == nil {
		t.Fatal("healthy usage.db did not open")
	}
	us.Close()

	// Invalid timezone: degraded, no panic, no error.
	if us, failed := openUsageStore(dir, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Not/AZone"}, true); us != nil || !failed {
		us.Close()
		t.Fatal("invalid timezone must degrade")
	}

	// Corrupt file: degraded.
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "usage.db"), []byte(strings.Repeat("garbage!", 1024)), 0600); err != nil {
		t.Fatal(err)
	}
	if us, failed := openUsageStore(bad, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, true); us != nil || !failed {
		us.Close()
		t.Fatal("corrupt usage.db must degrade")
	}
	if us, failed := openUsageStore(bad, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, false); us != nil || !failed {
		us.Close()
		t.Fatal("corrupt usage.db must degrade when disabled too")
	}

	// Unwritable location (data dir is a regular file): degraded.
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if us, failed := openUsageStore(file, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, true); us != nil || !failed {
		us.Close()
		t.Fatal("unwritable usage.db path must degrade")
	}

	// Disabled and never created: skipped without creating the file.
	empty := t.TempDir()
	if us, failed := openUsageStore(empty, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, false); us != nil || failed {
		us.Close()
		t.Fatal("disabled usage must not create usage.db")
	}
	if _, err := os.Stat(filepath.Join(empty, "usage.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("usage.db created while disabled: %v", err)
	}
	// Disabled but existing history: still opened for viewing.
	if us, failed := openUsageStore(dir, "inst-1", keyCheck, usagestore.Config{PlatformTimezone: "Asia/Shanghai"}, false); us == nil || failed {
		t.Fatal("existing usage.db must open while disabled")
	} else {
		us.Close()
	}
}

// With both databases as the server opens them, the history follows a card from
// stock to its owner, an erasure of the owner's use, and the card's deletion.
func TestQuotaHistoryFollowsACard(t *testing.T) {
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	v, err := vault.New(make([]byte, 32))
	ok(err)
	st, err := store.Open(filepath.Join(dir, "accts.db"), v)
	ok(err)
	defer st.Close()
	now := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	st.SetClock(func() time.Time { return now })
	us, _ := openUsageStore(dir, st.InstallationID(), v.UsageDedupKeyCheck, usagestore.Config{MissingAccounts: st.MissingAccounts, MissingTenants: st.MissingTenants}, true)
	defer us.Close()
	var assigned int64
	st.SetOnQuotaRead(func(r store.QuotaReading) {
		reading := cardReading(r)
		if reading.StartedAt != assigned {
			t.Errorf("history assignment start %d, want %d", reading.StartedAt, assigned)
		}
		ok(us.RecordQuotaReading(reading))
	})

	const mail = "card@example.test"
	id, err := st.CreateExclusive(store.ExclusiveInput{Email: mail, Password: "pw", TOTPSecret: "JBSWY3DPEHPK3PXP"}, "platform")
	ok(err)
	ok(st.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: mail, ChatGPTAccountID: "ws", ChatGPTUserID: "u", PlanType: "plus", ATExpiresAt: now.Add(200 * time.Hour).Unix(), SourceKind: "login",
		Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt", ChatGPTAccountID: "ws"}}))
	reset := now.Add(4 * time.Hour)
	read := func(used float64) {
		t.Helper()
		now = now.Add(10 * time.Minute)
		card, err := st.Exclusive(id)
		ok(err)
		_, err = st.SaveExclusiveQuota(card, "plus", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: used, PrimaryResetAt: reset.UTC().Format(time.RFC3339),
			HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 5}, "", false)
		ok(err)
	}
	left := func(want ...float64) {
		t.Helper()
		list, err := us.QuotaHistory(id, 0, 1<<40)
		ok(err)
		var got []float64
		for _, w := range list {
			if w.Seconds == 18000 {
				for _, r := range w.Rows {
					if got = append(got, r[2]); int64(r[3]) != reset.Unix() {
						t.Fatal("reset", r)
					}
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	read(0)
	owner, err := st.CreateTenant(store.TenantInput{Name: "owner", Username: "owner", Password: "demo-password-1", UserKind: store.UserKindExclusive, MaxDevices: 1, MaxSharedGrants: 1}, "platform")
	ok(err)
	ok(st.AssignExclusive(id, owner, "platform"))
	assigned = now.Unix()
	read(10)
	read(10)
	read(25)
	us.RunMaintenance()
	left(100, 90, 75)
	if card, err := st.Exclusive(id); err != nil || card.Quota[0].Remaining != 75 {
		t.Fatal(card.Quota, err)
	}
	_, err = us.RequestTenantErasure(owner)
	ok(err)
	us.RunMaintenance()
	left(100) // from before it was the owner's
	p, err := st.PreviewAccountDeletion(id)
	ok(err)
	_, err = st.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, Reason: "test"})
	ok(err)
	us.RunMaintenance()
	left()
}
