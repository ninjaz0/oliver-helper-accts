package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// egressNotice is what the desktop client says when signing in.
const egressNotice = "服务器启用出口观测后，Agent 运行期间约每 5 秒记录一次 ACCTS 看到的本机公网 IP 并估算地区，供平台管理员查看，保留 180 天。停止运行即停止记录。"

func main() {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		log.Fatal(err)
	}
	defaultStateDir := filepath.Join(cfgDir, "oliver-accts")

	serverURL := flag.String("server", "", "Control Plane Agent Gateway URL (e.g. https://127.0.0.1:8788)")
	insecureLocal := flag.Bool("insecure-local", false, "Allow plain HTTP for loopback testing only")
	caPath := flag.String("ca", "", "Trusted server CA / self-signed server cert PEM")
	stateDir := flag.String("state-dir", defaultStateDir, "Private directory for device certificate and stash")
	identityPath := flag.String("identity", "", "Device Ed25519 mTLS identity PEM (defaults to <state-dir>/device.pem)")
	name := flag.String("name", "", "Device display name for enroll")
	code := flag.String("code", "", "One-time enrollment code (reads from stdin if omitted during enroll)")
	codexHomesFlag := flag.String("codex-home", "", "Optional comma-separated CODEX_HOME directories (defaults to $CODEX_HOME or ~/.codex)")
	socketPath := flag.String("socket", "", "Local Unix domain socket path for serve-local (defaults to <state-dir>/agent.sock)")
	mode := flag.String("mode", "background", "serve-local: background or session")
	protocol := flag.Int("protocol", 2, "Local protocol version")
	schema := flag.Int("schema", agent.SnapshotSchemaVersion, "Snapshot schema version")
	flag.Parse()
	action := flag.Arg(0)
	switch action {
	case "serve-local", "check-compat", "inspect-local", "inspect-cloud", "check-update", "observe-egress":
		if flag.NArg() > 1 {
			if err := flag.CommandLine.Parse(flag.Args()[1:]); err != nil {
				log.Fatal(err)
			}
		}
	}

	if action == "" {
		fmt.Fprintf(os.Stderr, "用法: accts-agent [选项] <enroll|run|status|return|renew|restore|serve-local|check-compat|inspect-local|inspect-cloud|check-update|observe-egress>\n")
		flag.PrintDefaults()
		os.Exit(2)
	}

	if action == "serve-local" || action == "run" {
		defer agent.StartProcessLog(*stateDir, "agent", agent.Build)()
	}
	var explicitHomes []string
	if strings.TrimSpace(*codexHomesFlag) != "" {
		for _, p := range strings.Split(*codexHomesFlag, ",") {
			if strings.TrimSpace(p) != "" {
				explicitHomes = append(explicitHomes, strings.TrimSpace(p))
			}
		}
	}
	codexHomes := agent.DiscoverCodexHomes(explicitHomes)

	if action == "check-compat" {
		h, err := agent.CheckCompat(*stateDir, explicitHomes, *protocol, *schema)
		if json.NewEncoder(os.Stdout).Encode(h) != nil || err != nil {
			os.Exit(1)
		}
		return
	}
	if action == "check-update" {
		var params json.RawMessage
		if json.NewDecoder(os.Stdin).Decode(&params) != nil {
			os.Exit(1)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := agent.CheckLocalUpdate(ctx, *stateDir, params)
		if err != nil || json.NewEncoder(os.Stdout).Encode(result) != nil {
			os.Exit(1)
		}
		return
	}
	if action == "inspect-cloud" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := json.NewEncoder(os.Stdout).Encode(agent.InspectCloud(ctx, *stateDir, *identityPath, explicitHomes)); err != nil {
			os.Exit(1)
		}
		return
	}
	if action == "inspect-local" {
		if err := json.NewEncoder(os.Stdout).Encode(agent.InspectLocal(*stateDir, *identityPath, explicitHomes)); err != nil {
			os.Exit(1)
		}
		return
	}
	if action == "observe-egress" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func() {
			// The desktop shell holds the other end. It closes when the shell
			// no longer wants this, and also when it crashes.
			_, _ = io.Copy(io.Discard, os.Stdin)
			stop()
		}()
		agent.ObserveEgress(ctx, *stateDir, *identityPath)
		return
	}
	if action != "serve-local" {
		if err := os.MkdirAll(*stateDir, 0700); err != nil {
			log.Fatal(err)
		}
	}
	idPath := *identityPath
	if idPath == "" {
		idPath = filepath.Join(*stateDir, "device.pem")
	}

	if action == "serve-local" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		srv, err := agent.NewLocalIPCServer(*stateDir, idPath, *socketPath, explicitHomes)
		if err != nil {
			log.Print("无法读取本机状态目录")
			return
		}
		if *mode != "background" && *mode != "session" {
			log.Fatal("无效的后台运行方式")
		}
		srv.HostMode = *mode
		srv.SystemLaunch = *mode == "background"
		if srv.SystemLaunch {
			watchIntervention(ctx, srv)
		}
		if *mode == "session" {
			// A parent that dies before hello cannot leave an orphan behind.
			timer := time.AfterFunc(8*time.Second, func() {
				if !srv.HasSessionParent() {
					stop()
				}
			})
			defer timer.Stop()
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx) }()
		select {
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				log.Print(err) // configuration or lock error: do not trigger a launchd restart loop
			}
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.ShutdownLocal(shutdown)
			select {
			case <-done:
			case <-shutdown.Done():
			}
		}
		return
	}

	var core *agent.Core
	switch action {
	case "restore", "return", "enroll", "renew", "run":
		var release func()
		core, release, err = agent.LockCLI(*stateDir, idPath, explicitHomes)
		if err != nil {
			log.Fatal(err)
		}
		defer release()
		codexHomes = core.CLIHomes()
		if action == "restore" {
			if err := core.RestoreCLI(); err != nil {
				log.Fatal(err)
			}
			fmt.Println("已完成本机恢复，未归还的独占登录保留在私有暂存区")
			return
		}
		if action == "return" {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := core.ReturnCLI(ctx, *serverURL, *caPath, *insecureLocal); err != nil {
				log.Fatal(err)
			}
			fmt.Println("已核实归还并恢复本机登录")
			return
		}
		if core.Snapshot().Lifecycle.PendingReturn != nil && action != "renew" {
			log.Fatal("请先完成待归还事项")
		}
	}
	if action == "status" && *serverURL == "" {
		d := agent.NewDaemon("", nil, *stateDir, codexHomes)
		out := map[string]any{
			"localState": d.CurrentState(),
			"hasStash":   d.Writer.HasStash(),
			"appInfo":    agent.DetectAppInfo(codexHomes),
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return
	}

	if _, err := agent.ValidateServerURL(*serverURL, *insecureLocal); err != nil {
		log.Fatalf("-server 地址无效: %v", err)
	}

	cert, fp, err := agent.LoadOrCreateIdentity(idPath, action == "enroll")
	if err != nil {
		log.Fatalf("加载设备证书失败 (%s): %v", idPath, err)
	}
	hc, err := agent.NewMTLSClient(cert, *caPath)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch action {
	case "enroll":
		devName := strings.TrimSpace(*name)
		if devName == "" {
			if h, err := os.Hostname(); err == nil && h != "" {
				devName = h
			} else {
				log.Fatal("enroll 需要通过 -name 指定设备名称")
			}
		}
		enrollCode := strings.TrimSpace(*code)
		if enrollCode == "" {
			fmt.Fprint(os.Stderr, "请输入一次性设备注册码: ")
			if _, err := fmt.Fscanln(os.Stdin, &enrollCode); err != nil {
				log.Fatal("未读取到注册码")
			}
		}
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		devID, tenantName, err := agent.Enroll(rctx, *serverURL, hc, enrollCode, devName, codexHomes)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		hint := caFlagHint(*caPath)
		if *insecureLocal {
			hint += "-insecure-local "
		}
		fmt.Printf("设备注册成功！\n  设备 ID: %s\n  所属租户: %s\n  证书指纹: %s\n  下一步执行: accts-agent -server %q %srun\n",
			devID, tenantName, fp[:16]+"...", *serverURL, hint)
		fmt.Println(egressNotice)

	case "renew":
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		newFP, err := agent.RenewIdentity(rctx, *serverURL, hc, idPath)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("设备证书已续期，新指纹 %s。请重启正在运行的 Agent。\n", newFP)

	case "run":
		d := agent.NewDaemon(*serverURL, hc, *stateDir, codexHomes)
		d.PersonalStash = agent.NewPersonalStash(*stateDir)
		log.Printf("Oliver ACCTS Agent 启动 (CODEX_HOME=%v, 指纹=%s...)", codexHomes, fp[:12])
		log.Print(egressNotice)
		ectx, cancel := context.WithCancel(ctx)
		observed := make(chan struct{})
		go func() {
			defer close(observed)
			agent.ObserveEgressCLI(ectx, *stateDir, *serverURL, *caPath, *insecureLocal, idPath)
		}()
		err := d.Run(ctx)
		cancel()
		<-observed
		if err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}

	case "status":
		d := agent.NewDaemon(*serverURL, hc, *stateDir, codexHomes)
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		remote, err := agent.FetchRemoteState(rctx, *serverURL, hc)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		out := map[string]any{
			"remote":     remote,
			"localState": d.CurrentState(),
			"hasStash":   d.Writer.HasStash(),
			"appInfo":    agent.DetectAppInfo(codexHomes),
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)

	default:
		log.Fatalf("未知子命令 %q，支持: enroll, run, status, return, renew, restore, serve-local", action)
	}
}

func caFlagHint(ca string) string {
	if ca == "" {
		return ""
	}
	return fmt.Sprintf("-ca %q ", ca)
}
