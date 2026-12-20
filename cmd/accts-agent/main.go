package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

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
	flag.Parse()

	action := flag.Arg(0)
	if action == "" {
		fmt.Fprintf(os.Stderr, "用法: accts-agent [选项] <enroll|run|status|return|renew|restore|serve-local>\n")
		flag.PrintDefaults()
		os.Exit(2)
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

	if err := os.MkdirAll(*stateDir, 0700); err != nil {
		log.Fatal(err)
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
			log.Fatal(err)
		}
		if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
		return
	}

	if action == "restore" {
		d := agent.NewDaemon("", nil, *stateDir, codexHomes)
		restored, err := d.Writer.WipeAndRestore()
		if err == nil {
			err = d.ClearLocalState()
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("已清除托管凭据，恢复原个人备份=%t\n", restored)
		return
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

	case "renew":
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		newFP, err := agent.RenewIdentity(rctx, *serverURL, hc, idPath)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("设备证书已续期，新指纹 %s。请重启正在运行的 Agent。\n", newFP)

	case "run":
		unlock, err := agent.AcquireStateLock(*stateDir)
		if err != nil {
			log.Fatal(err)
		}
		defer unlock()
		d := agent.NewDaemon(*serverURL, hc, *stateDir, codexHomes)
		d.PersonalStash = agent.NewPersonalStash(*stateDir)
		log.Printf("Oliver ACCTS Agent 启动 (CODEX_HOME=%v, 指纹=%s...)", codexHomes, fp[:12])
		if err := d.Run(ctx); err != nil && ctx.Err() == nil {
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

	case "return":
		d := agent.NewDaemon(*serverURL, hc, *stateDir, codexHomes)
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := d.VoluntaryReturn(rctx)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("已成功归还授权/租约，并已清理本地托管凭据及恢复个人备份。")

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
