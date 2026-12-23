package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// keychain keeps the password of the everyday key, so that whoever builds a
// release can sign it without ever seeing the password.
type keychain interface {
	store(item, password string) error
	load(item string) (string, error)
	remove(item string) error
}

const (
	keychainAccount = "release"
	// The keychain may ask a question that nobody is there to answer.
	keychainWait = time.Minute
)

// An item gets a random name, which is only written into the file of its key.
// A new key therefore never overwrites the password of the one before.
var keychainItem = regexp.MustCompile(`^release-key-[0-9a-f]{16}$`)

func newKeychainItem() (item, password string) {
	raw := make([]byte, 8+32)
	_, _ = rand.Read(raw)
	return "release-key-" + hex.EncodeToString(raw[:8]), hex.EncodeToString(raw[8:])
}

// macKeychain uses the security command of macOS with the login keychain. Its
// items stay on this computer, unlike those of iCloud.
type macKeychain struct {
	// run starts security and returns its output and exit status. Neither of
	// the outputs may be shown: they could contain the password.
	run func(stdin string, args ...string) (out string, status int, err error)
}

func systemKeychain() keychain {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return macKeychain{run: runSecurity}
}

func runSecurity(stdin string, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keychainWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", 0, errors.New("钥匙串没有回应，可能在这台 Mac 的屏幕上等待确认")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out.String(), exit.ExitCode(), nil
	}
	if err != nil {
		return "", 0, errors.New("无法运行 macOS 的 security 命令")
	}
	return out.String(), 0, nil
}

func (k macKeychain) file() (string, error) {
	out, status, err := k.run("", "login-keychain")
	if err != nil {
		return "", err
	}
	path := strings.Trim(strings.TrimSpace(out), `"`)
	if status != 0 || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\"\\\n\r") {
		return "", errors.New("找不到这台 Mac 的登录钥匙串")
	}
	return path, nil
}

// store passes the password on standard input. As an argument every other
// program on this computer could read it.
func (k macKeychain) store(item, password string) error {
	raw, err := hex.DecodeString(password)
	if err != nil || len(raw) < 32 || !keychainItem.MatchString(item) {
		return errors.New("钥匙串条目无效")
	}
	path, err := k.file()
	if err != nil {
		return err
	}
	// security reports a failed line only on its error output. The caller reads
	// the password back anyway.
	_, status, err := k.run(fmt.Sprintf("add-generic-password -a %s -s %s -w %s \"%s\"\n", keychainAccount, item, password, path), "-i")
	if err != nil {
		return err
	}
	if status != 0 {
		return keychainError(status)
	}
	return nil
}

func (k macKeychain) load(item string) (string, error) {
	if !keychainItem.MatchString(item) {
		return "", errors.New("钥匙串条目无效")
	}
	path, err := k.file()
	if err != nil {
		return "", err
	}
	out, status, err := k.run("", "find-generic-password", "-a", keychainAccount, "-s", item, "-w", path)
	if err != nil {
		return "", err
	}
	if status != 0 {
		return "", keychainError(status)
	}
	password := strings.TrimRight(out, "\r\n")
	if password == "" {
		return "", errors.New("钥匙串里的口令是空的")
	}
	return password, nil
}

func (k macKeychain) remove(item string) error {
	if !keychainItem.MatchString(item) {
		return errors.New("钥匙串条目无效")
	}
	path, err := k.file()
	if err != nil {
		return err
	}
	_, status, err := k.run("", "delete-generic-password", "-a", keychainAccount, "-s", item, path)
	if err == nil && status != 0 {
		err = keychainError(status)
	}
	return err
}

// The exit status is the last byte of the error number of macOS.
func keychainError(status int) error {
	switch status {
	case 44: // errSecItemNotFound
		return errors.New("钥匙串里没有这把密钥的口令")
	case 36, 51, 128: // errSecInteractionNotAllowed, errSecAuthFailed, errSecUserCanceled
		return errors.New("钥匙串已锁定或拒绝访问，请先在这台 Mac 上登录并解锁钥匙串")
	}
	return fmt.Errorf("钥匙串操作失败 (%d)", status)
}
