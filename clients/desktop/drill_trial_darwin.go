//go:build trial

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// drillCall switches the background service of a trial build on and off without
// anybody clicking: --drill-service on, off or status.
func drillCall(args []string) bool {
	if len(args) != 3 || args[1] != "--drill-service" {
		return false
	}
	s := systemService{}
	var err error
	switch args[2] {
	case "on":
		// As if hosting had been switched on before, with nobody signed in.
		var cfg string
		if cfg, err = os.UserConfigDir(); err == nil {
			dir := filepath.Join(cfg, agent.DataFolder)
			raw, _ := json.Marshal(map[string]any{"version": 1, "intent": "auto", "epoch": 1})
			err = os.MkdirAll(dir, 0o700)
			if err == nil {
				err = os.WriteFile(filepath.Join(dir, "lifecycle.json"), raw, 0o600)
			}
		}
		if err == nil {
			err = s.register()
		}
	case "off":
		err = s.forget()
	}
	fmt.Println(s.status(), err)
	return true
}
