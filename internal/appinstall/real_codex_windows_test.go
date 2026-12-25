package appinstall

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// newUser: the one of the machine in CI is new enough.
func newUser(*testing.T) {}

// pathOfUser is the value as it is stored, with its type.
func pathOfUser(t *testing.T) string {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, userEnvironment, registry.QUERY_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	v, kind, err := k.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d %t %s", kind, err == nil, v)
}

const whereCodex = "where codex"

var terminals = map[string]string{"Command Prompt": ""}

func inTerminal(ctx context.Context, _, line string) (string, error) { return newTerminal(ctx, line) }

// newTerminal uses the environment that Windows gives to new programs, not the
// one of this test.
func newTerminal(ctx context.Context, line string) (string, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer token.Close()
	env, err := token.Environ(false)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "cmd.exe", append([]string{"/d", "/c"}, strings.Fields(line)...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
