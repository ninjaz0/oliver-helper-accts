//go:build trial && (darwin || windows)

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// drillCore signs in to nothing. The window stays until somebody closes it.
type drillCore struct{}

func (drillCore) Call(_ context.Context, method string, _ json.RawMessage) (any, error) {
	switch method {
	case "exclusive_login_start", "exclusive_login_status", "exclusive_login_cancel":
		return agent.CardSignin{Flow: "drill", CardID: "drill", Phase: agent.SigninOpen, Link: agent.DefaultServerURL + "/signin"}, nil
	}
	return nil, errors.New("only a drill")
}

// drillSignin opens the real window for signing in, with a page of the drill in
// it: --drill-signin. An update must wait for its end.
func drillSignin(s *Shell) {
	if slices.Contains(os.Args, "--drill-signin") {
		s.bridge.signin.core = drillCore{}
		_ = s.bridge.signin.start("drill")
	}
}
