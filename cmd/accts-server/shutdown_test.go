package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// Without a watch http.Server.Shutdown waits for five seconds here.
func TestUnusedConnectionsAreNotWaitedFor(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	began, finish := make(chan struct{}), make(chan struct{})
	var unused unusedConns
	web := &http.Server{ConnState: unused.watch, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(began)
			<-finish
		}
		fmt.Fprint(w, "done")
	})}
	go web.Serve(l)
	defer web.Close()
	open := func(send string) net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := io.WriteString(c, send); err != nil {
			t.Fatal(err)
		}
		return c
	}
	answer := func(c net.Conn) string {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	kept := open("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if got := answer(kept); got != "done" {
		t.Fatal(got)
	}
	open("")
	open("GET / HTTP/1.1\r\nHo") // whoever sent this has gone
	slow := open("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
	<-began
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		unused.mu.Lock()
		n := len(unused.all)
		unused.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("connections that count as unused:", n)
		}
	}

	from, ended := time.Now(), make(chan error, 1)
	go func() { ended <- web.Shutdown(t.Context()) }()
	unused.close()
	select {
	case err := <-ended:
		t.Fatal("did not wait for a request that is being answered", err)
	case <-time.After(700 * time.Millisecond):
	}
	close(finish)
	if got := answer(slow); got != "done" {
		t.Fatal(got)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(from); took > 4*time.Second {
		t.Fatal("waited for connections that nobody uses", took)
	}
}

// slowPay is a provider that takes its time to confirm a payment.
type slowPay struct{ server.PaymentChannel }

func (slowPay) Verify(q url.Values) (zpay.Payment, error) {
	return zpay.Payment{No: q.Get("out_trade_no"), TradeNo: "trade", Amount: 5000, Paid: true}, nil
}

func (slowPay) Query(ctx context.Context, no string) (zpay.Payment, error) {
	fmt.Println("asking the provider")
	select {
	case <-time.After(1500 * time.Millisecond):
		return zpay.Payment{No: no, TradeNo: "trade", Amount: 5000, Paid: true}, nil
	case <-ctx.Done():
		return zpay.Payment{}, ctx.Err()
	}
}

// The program ends as systemd ends it, while a computer sleeps, the proxy has a
// connection that it has not used, and a payment is being booked.
func TestServerEndsWithoutWaitingForNobody(t *testing.T) {
	if dir := os.Getenv("ACCTS_TEST_END_CHILD"); dir != "" {
		flag.CommandLine = flag.NewFlagSet("accts-server", flag.ExitOnError)
		os.Args = []string{"accts-server", "-data", dir, "-listen", os.Getenv("ACCTS_TEST_ADDR")}
		newServer = func(st *store.Store, oa *oauth.Client, c *scheduler.Coordinator, h *hub.Hub, cfg server.Config) *server.Server {
			cfg.Payments = slowPay{}
			return server.New(st, oa, c, h, cfg)
		}
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the server runs on Linux, and Windows cannot ask a program to end")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	must(os.Chmod(dir, 0700))
	t.Setenv("ACCTS_MASTER_KEY", "")
	t.Setenv("ACCTS_ADMIN_KEY", "")
	v, err := vault.LoadExistingOrCreate(dir, false)
	must(err)
	st, err := store.Open(filepath.Join(dir, "accts.db"), v)
	must(err)
	tenant, err := st.CreateTenant(store.TenantInput{Name: "one", Username: "one", Password: "demo-password-1", MaxDevices: 1, MaxSharedGrants: 1}, "platform")
	must(err)
	_, _, token, err := st.BindDevice(tenant, "computer", "", "", "", store.AppInfo{})
	must(err)
	bought, err := st.Checkout(store.Buyer{Tenant: tenant}, zpay.Provider, store.Checkout{Idem: store.NewID("i"), Amount: 5000})
	must(err)
	must(st.Close())

	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	addr := l.Addr().String()
	must(l.Close())
	t.Setenv("ACCTS_TEST_END_CHILD", dir)
	t.Setenv("ACCTS_TEST_ADDR", addr)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerEndsWithoutWaitingForNobody$")
	out, err := cmd.StdoutPipe()
	must(err)
	cmd.Stderr = cmd.Stdout
	must(cmd.Start())
	defer cmd.Process.Kill()
	lines := make(chan string, 1000)
	go func() {
		defer close(lines)
		for in := bufio.NewScanner(out); in.Scan(); {
			lines <- in.Text()
		}
	}()
	var said []string
	waitFor := func(what string) {
		t.Helper()
		for line := range lines {
			if said = append(said, line); strings.Contains(line, what) {
				return
			}
		}
		t.Fatalf("never said %q:\n%s", what, strings.Join(said, "\n"))
	}
	waitFor("Control Plane listening")

	conn, _, err := websocket.Dial(ctx, "http://"+addr+"/agent/v2/stream", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, "X-Accts-Build": {"720"}}})
	must(err)
	defer conn.CloseNow()
	_, _, err = conn.Read(ctx) // The welcome. It sleeps from now on.
	must(err)
	paid := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + addr + "/api/payments/zpay/notify?out_trade_no=" + bought.Topup.No)
		if err != nil {
			paid <- err.Error()
			return
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		paid <- res.Status + " " + string(body)
	}()
	waitFor("asking the provider")
	idle, err := net.Dial("tcp", addr)
	must(err)
	defer idle.Close()
	time.Sleep(50 * time.Millisecond) // until the server has accepted it

	from := time.Now()
	must(cmd.Process.Signal(syscall.SIGTERM))
	for line := range lines {
		said = append(said, line)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%v:\n%s", err, strings.Join(said, "\n"))
	}
	took := time.Since(from)
	if got := <-paid; got != "200 OK success" {
		t.Fatal("the payment was cut off: ", got)
	}
	if took > 4*time.Second {
		t.Fatal("took", took)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != hub.CloseCodeServerClosing {
		t.Fatal("the computer was not told", err)
	}
	st, err = store.Open(filepath.Join(dir, "accts.db"), v)
	must(err)
	defer st.Close()
	if w, err := st.Wallet(tenant); err != nil || w.Cash != 5000 {
		t.Fatal("not booked", w, err)
	}
	t.Logf("ended %.0f ms after the signal, 1500 of them for the payment", float64(took.Microseconds())/1000)
}
