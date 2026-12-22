package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

// egressNotice is what the desktop client says when signing in.
const egressNotice = "服务器启用出口观测后，Agent 运行期间约每 5 秒记录一次 ACCTS 看到的本机公网 IP 并估算地区，供平台管理员查看，保留 180 天。停止运行即停止记录。"

type cliIO struct {
	in          io.Reader
	out, stderr io.Writer
	configDir   func() (string, error)
}

func main() {
	os.Exit(runCLI(context.Background(), os.Args[1:], cliIO{os.Stdin, os.Stdout, os.Stderr, os.UserConfigDir}))
}
func runCLI(ctx context.Context, args []string, streams cliIO) int {
	o, err := parseArgs(args)
	if err != nil {
		if o.json {
			_ = streams.encode(writeResult{Action: o.action, ErrorCode: "invalid_arguments", Message: oauth.SanitizeError(err)})
		}
		fmt.Fprintln(streams.stderr, err)
		_ = usage(streams.stderr)
		return 2
	}
	switch {
	case o.help:
		err = usage(streams.out)
	case o.action == "version":
		_, err = fmt.Fprintln(streams.out, agent.BuildVersion())
	default:
		if o.dir == "" {
			var dir string
			dir, err = streams.configDir()
			o.dir = filepath.Join(dir, "oliver-accts")
			if err != nil && o.json {
				_ = streams.encode(writeResult{Action: o.action, ErrorCode: "config_dir", Message: oauth.SanitizeError(err)})
			}
		}
		if err == nil {
			if o.identity == "" {
				o.identity = filepath.Join(o.dir, "device.pem")
			}
			ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			err = streams.execute(ctx, o)
		}
	}
	if err != nil {
		fmt.Fprintln(streams.stderr, oauth.SanitizeError(err))
		return 1
	}
	return 0
}
func (s cliIO) encode(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	n, err := s.out.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
func (s cliIO) readCode(ctx context.Context) (code string, err error) {
	if f, ok := s.in.(*os.File); ok {
		restore, e := hideEcho(f)
		if e != nil {
			return "", e
		}
		if restore != nil {
			defer func() { err = errors.Join(err, restore()); fmt.Fprintln(s.stderr) }()
			fmt.Fprint(s.stderr, "请输入一次性设备注册码 ")
		}
	}
	result := make(chan string, 1)
	go func() {
		scan := bufio.NewScanner(s.in)
		if scan.Scan() {
			result <- strings.TrimSpace(scan.Text())
		} else {
			result <- ""
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case code = <-result:
		if code == "" {
			return "", errors.New("未读取到注册码")
		}
		return code, ctx.Err()
	}
}

type writeResult struct {
	Action         string `json:"action"`
	OK             bool   `json:"ok"`
	Message        string `json:"message"`
	ErrorCode      string `json:"errorCode"`
	LocalCleaned   bool   `json:"localCleaned"`
	CloudConfirmed bool   `json:"cloudConfirmed"`
	Pending        bool   `json:"pending"`
}

func (s cliIO) execute(ctx context.Context, o options) (result error) {
	r := writeResult{Action: o.action}
	if o.json {
		defer func() {
			r.OK = result == nil
			if result != nil {
				r.Message = oauth.SanitizeError(result)
				r.ErrorCode = o.action + "_failed"
			}
			result = errors.Join(result, s.encode(r))
		}()
	}
	success := func(message string) error {
		r.Message = message
		r.CloudConfirmed = o.action != "restore"
		if o.json {
			return nil
		}
		_, err := fmt.Fprintln(s.out, message)
		return err
	}
	switch o.action {
	case "check-compat":
		h, err := agent.CheckCompat(o.dir, o.homes, o.protocol, o.schema)
		return errors.Join(err, s.encode(h))
	case "inspect-local":
		return s.encode(agent.InspectLocal(o.dir, o.identity, o.homes))
	case "inspect-cloud":
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return s.encode(agent.InspectCloud(ctx, o.dir, o.identity, o.homes))
	case "check-update":
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		input := make(chan []byte, 1)
		go func() {
			b, err := io.ReadAll(io.LimitReader(s.in, 65537))
			if err != nil || len(b) > 65536 {
				b = nil
			}
			input <- bytes.TrimSpace(b)
		}()
		var b []byte
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b = <-input:
		}
		if !json.Valid(b) || b[0] != '{' {
			return errors.New("更新检查输入无效，需要单个 JSON 对象")
		}
		res, err := agent.CheckLocalUpdate(ctx, o.dir, b)
		if err != nil {
			return fmt.Errorf("检查更新失败 %w", err)
		}
		return s.encode(res)
	case "serve-local":
		return serveLocal(ctx, o)
	case "observe-egress":
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			// The desktop shell holds the other end. It closes when the shell
			// no longer wants this, and also when it crashes.
			_, _ = io.Copy(io.Discard, s.in)
			stop()
		}()
		agent.ObserveEgress(ctx, o.dir, o.identity)
		return nil
	case "status":
		state, err := agent.ReadCLIStatus(o.dir, o.identity, o.homes)
		if err != nil {
			return err
		}
		if o.server != "" {
			cert, _, err := agent.LoadOrCreateIdentity(o.identity, false)
			if err != nil {
				return err
			}
			hc, err := agent.NewMTLSClient(cert, o.ca)
			if err != nil {
				return err
			}
			defer hc.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			state["remote"], err = agent.FetchRemoteState(ctx, o.server, hc)
			if err != nil {
				return err
			}
		}
		return s.encode(state)
	case "enroll":
		if o.name == "" {
			o.name, _ = os.Hostname()
		}
		if strings.TrimSpace(o.name) == "" {
			return errors.New("需要指定 -name")
		}
		if o.code == "" {
			var err error
			o.code, err = s.readCode(ctx)
			if err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	lock := agent.LockCLI
	if o.action == "renew" || o.action == "enroll" {
		lock = agent.LockIdentityCLI
	}
	c, release, err := lock(o.dir, o.identity, o.homes)
	if err != nil {
		return err
	}
	defer release()
	if o.json {
		defer func() {
			clean, pending := c.CLIWriteState()
			r.LocalCleaned = (o.action == "restore" || o.action == "return") && clean
			r.Pending = pending || agent.InspectIdentity(o.identity).HasPendingRenew
		}()
	}
	if o.action != "run" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	switch o.action {
	case "restore":
		if err = c.RestoreCLI(); err != nil {
			return err
		}
		if c.LeaseGone() {
			return success("已保留当前登录并退出托管。本机没有可归还的独占登录，请联系管理员处理该授权")
		}
		return success("已完成本机恢复，未归还的独占登录保留在私有暂存区")
	case "return":
		if err = c.ReturnCLI(ctx, o.server, o.ca, o.insecure); err != nil {
			return err
		}
		return success("已核实归还并恢复本机登录")
	}
	if err = c.CheckCLIIdentity(o.action, o.server); err != nil {
		return err
	}
	if agent.PACOnly() {
		fmt.Fprintln(s.stderr, "系统仅配置了 PAC，本程序不解析 PAC，请按需设置 HTTPS_PROXY")
	}
	if o.ca != "" {
		hc, err := agent.NewBearerClient("", o.ca)
		if err != nil {
			return err
		}
		hc.CloseIdleConnections()
	}
	if o.action == "run" || o.action == "renew" {
		info := agent.InspectIdentity(o.identity)
		if info.Expired && !info.HasPendingRenew {
			return errors.New("设备证书已过期，无法续期。请保留原数据目录和归还待办，联系管理员核实设备后重新登记")
		}
		if o.action == "run" && info.NotAfter != "" && info.DaysRemaining <= 14 {
			fmt.Fprintf(s.stderr, "证书即将过期，请在到期前执行 accts-agent renew -server %q 并沿用当前身份和 CA 参数\n", o.server)
		}
	}
	cert, fp, err := agent.LoadOrCreateIdentity(o.identity, o.action == "enroll")
	if err != nil {
		return err
	}
	hc, err := agent.NewMTLSClient(cert, o.ca)
	if err != nil {
		return err
	}
	defer hc.CloseIdleConnections()
	switch o.action {
	case "enroll":
		if err = c.EnrollCLI(ctx, o.server, o.ca, o.insecure, hc, o.code, o.name); err != nil {
			return err
		}
		fmt.Fprintln(s.stderr, egressNotice)
		return success(fmt.Sprintf("设备注册成功，指纹 %.16s…\n运行参数 server=%q ca=%q insecure-local=%t state-dir=%q identity=%q codex-home-path=%q", fp, o.server, o.ca, o.insecure, o.dir, o.identity, c.CLIHomes()))
	case "renew":
		fp, err = c.RenewCLI(ctx, o.server, hc)
		if err != nil {
			return err
		}
		return success("设备证书已续期，新指纹 " + fp)
	case "run":
		defer agent.StartProcessLog(o.dir, "agent", agent.Build)()
		defer func() {
			if result != nil {
				log.Printf("level=ERROR 常驻连接终止 %s", oauth.SanitizeError(result))
			}
		}()
		if err = c.InitializeCLI(); err != nil {
			return err
		}
		d := agent.NewDaemon(o.server, hc, o.dir, c.CLIHomes())
		d.PersonalStash = agent.NewPersonalStash(o.dir)
		events := make(chan string, 32)
		done := make(chan struct{})
		go func() {
			defer close(done)
			last := ""
			for line := range events {
				if line != last {
					fmt.Fprintln(s.stderr, line)
					last = line
				}
			}
		}()
		// A deferred desktop relaunch may finish after the daemon stops.
		var eventMu sync.Mutex
		closed := false
		d.OnEvent = func(ev agent.DaemonEvent) {
			eventMu.Lock()
			defer eventMu.Unlock()
			if closed {
				return
			}
			line := oauth.SanitizeText(ev.Kind + " " + ev.State + " " + ev.Detail)
			select {
			case events <- line:
			default:
			}
		}
		fmt.Fprintln(s.stderr, egressNotice)
		ectx, cancel := context.WithCancel(ctx)
		observed := make(chan struct{})
		go func() {
			defer close(observed)
			agent.ObserveEgressCLI(ectx, o.dir, o.server, o.ca, o.insecure, o.identity)
		}()
		err = d.Run(ctx)
		cancel()
		<-observed
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			err = nil
		}
		err = errors.Join(err, d.PrepareShutdown())
		eventMu.Lock()
		closed = true
		close(events)
		eventMu.Unlock()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		return err
	}
	return errUsage
}
func serveLocal(parent context.Context, o options) error {
	defer agent.StartProcessLog(o.dir, "agent", agent.Build)()
	ctx, stop := context.WithCancel(parent)
	defer stop()
	srv, err := agent.NewLocalIPCServer(o.dir, o.identity, o.socket, o.homes)
	if err == nil {
		srv.HostMode = o.mode
		srv.SystemLaunch = o.mode == "background"
		if srv.SystemLaunch {
			watchIntervention(ctx, srv)
		} else {
			timer := time.AfterFunc(8*time.Second, func() {
				if !srv.HasSessionParent() {
					log.Print("level=WARN 父进程握手超时，结束会话")
					stop()
				}
			})
			defer timer.Stop()
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx) }()
		select {
		case err = <-done:
			if ctx.Err() != nil {
				return nil
			}
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = srv.ShutdownLocal(shutdown)
			select {
			case <-done:
			case <-shutdown.Done():
				return shutdown.Err()
			}
		}
	}
	if err != nil {
		log.Printf("level=ERROR 本机服务启动或退出失败 %s", oauth.SanitizeError(err))
		if o.mode == "background" && os.Getppid() == 1 {
			return nil
		}
	}
	return err
}
