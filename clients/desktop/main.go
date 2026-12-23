// Command OliverACCTS is the cross-platform Wails desktop client.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func main() { os.Exit(startDesktop()) }
func startDesktop() (code int) {
	if handleInstaller() {
		return 0
	}
	if code, ran := signinProcessMain(os.Args); ran {
		return code
	}
	if code, ran := practiceMain(os.Args); ran {
		return code
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return 1
	}
	dir := filepath.Join(cfg, agent.DataFolder)
	agent.AppVersion = AppVersion
	defer agent.StartProcessLog(dir, "desktop", AppVersion)()
	defer func() {
		if v := recover(); v != nil {
			agent.RecordCrash(dir, "desktop", "recovered_panic", 0, fmt.Sprint(v)+"\n"+string(debug.Stack()))
			fmt.Fprintln(os.Stderr, "操作异常，已记录")
			code = 1
		}
	}()
	if drillCrash(AppBuild) {
		return 3
	}
	if !checkWebView2Runtime() {
		return 1
	}
	return run()
}
