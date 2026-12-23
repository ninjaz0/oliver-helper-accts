// Command accts-sign makes the keys for releases and signs releases with them.
// Clients install an update by themselves only with such a signature.
//
//	accts-sign keygen -name main -private <file>     make a key, once
//	accts-sign adopt  -private <file>                write the public half of a key again
//	accts-sign check  -private <file>                make sure that a key can be used
//	accts-sign sign   -private <file> -dir <release> sign release-<build>.json
//	accts-sign verify -dir <release>                 check the signature and the files
//	accts-sign keys                                  fail unless this source has both keys
//
// The password is only read from the terminal, never from an argument or the
// environment. See docs/auto-update/keys.md for who signs.
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

const (
	keyFormat   = "oliver-accts-release-key-v1"
	keyRounds   = 1_000_000
	minPassword = 12
	keysFile    = "internal/update/release_keys.txt"
)

type tool struct {
	out      io.Writer
	password func(prompt string) (string, error)
	confirm  func(prompt string) (string, error)
	keys     []update.ReleaseKey
	keysErr  error
}

func main() {
	t := tool{out: os.Stdout, password: func(p string) (string, error) { return ask(p, true) }, confirm: func(p string) (string, error) { return ask(p, false) },
		keys: update.BuiltinKeys(), keysErr: update.CheckBuiltinKeys()}
	if err := t.run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "accts-sign:", err)
		os.Exit(1)
	}
}

func (t tool) run(args []string) error {
	if len(args) == 0 {
		return errors.New("用法 accts-sign keygen | adopt | check | sign | verify | keys")
	}
	fs := flag.NewFlagSet("accts-sign "+args[0], flag.ContinueOnError)
	name := fs.String("name", "", "main（日常）或 backup（备用）")
	private := fs.String("private", "", "加密的私钥文件")
	keys := fs.String("keys", keysFile, "写入公钥的文件")
	dir := fs.String("dir", "", "accts-release 的输出目录")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("不接受位置参数")
	}
	need := func(v, flag string) error {
		if v == "" {
			return fmt.Errorf("需要 -%s", flag)
		}
		return nil
	}
	switch args[0] {
	case "keys":
		if t.keysErr != nil {
			return t.keysErr
		}
		for _, k := range t.keys {
			fmt.Fprintf(t.out, "%s %s\n", k.Name, k.ID())
		}
		return nil
	case "keygen":
		if err := need(*private, "private"); err != nil {
			return err
		}
		return t.keygen(*name, *private, *keys)
	case "adopt":
		// keygen was interrupted after it had written the private key.
		if err := need(*private, "private"); err != nil {
			return err
		}
		password, err := t.password(fmt.Sprintf("%s 的口令：", filepath.Base(*private)))
		if err != nil {
			return err
		}
		k, _, err := open(*private, password)
		if err != nil {
			return err
		}
		if err := publish(k, *keys); err != nil {
			return err
		}
		fmt.Fprintf(t.out, "公钥 %s %s 已写入：%s\n", k.Name, k.ID(), *keys)
		return nil
	case "check":
		if err := need(*private, "private"); err != nil {
			return err
		}
		k, _, err := t.unlock(*private)
		if err != nil {
			return err
		}
		fmt.Fprintf(t.out, "口令正确，可以使用：%s %s\n", k.Name, k.ID())
		return nil
	case "sign":
		if err := errors.Join(need(*private, "private"), need(*dir, "dir")); err != nil {
			return err
		}
		return t.sign(*private, *dir)
	case "verify":
		if err := need(*dir, "dir"); err != nil {
			return err
		}
		return t.verify(*dir)
	}
	return fmt.Errorf("未知命令 %q", args[0])
}

type keyFile struct {
	Format string `json:"format"`
	Name   string `json:"name"`
	Public string `json:"public"`
	Rounds int    `json:"rounds"`
	Salt   []byte `json:"salt"`
	Nonce  []byte `json:"nonce"`
	Sealed []byte `json:"sealed"`
}

func sealer(password string, salt []byte, rounds int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, password, salt, rounds, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (t tool) keygen(name, private, keysPath string) error {
	if name != "main" && name != "backup" {
		return errors.New("-name 只能是 main（日常）或 backup（备用）")
	}
	if _, err := unpublished(name, keysPath); err != nil {
		return err
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s 已经存在，不会覆盖", private)
	}
	if repo := repository(private); repo != "" {
		return fmt.Errorf("私钥不能放在代码仓库 %s 里", repo)
	}
	password, err := t.password(fmt.Sprintf("为 %s 设置口令（至少 %d 个字符）：", name, minPassword))
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(password) < minPassword {
		return fmt.Errorf("口令至少 %d 个字符", minPassword)
	}
	again, err := t.password("再输入一次：")
	if err != nil {
		return err
	}
	if again != password {
		return errors.New("两次输入的口令不一致")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	k := update.ReleaseKey{Name: name, Public: pub}
	f := keyFile{Format: keyFormat, Name: name, Public: k.String(), Rounds: keyRounds, Salt: make([]byte, 16), Nonce: make([]byte, 12)}
	_, _ = rand.Read(f.Salt)
	_, _ = rand.Read(f.Nonce)
	aead, err := sealer(password, f.Salt, f.Rounds)
	if err != nil {
		return err
	}
	f.Sealed = aead.Seal(nil, f.Nonce, priv.Seed(), []byte(f.Public))
	raw, _ := json.MarshalIndent(f, "", "  ")
	if err := os.MkdirAll(filepath.Dir(private), 0o700); err != nil {
		return err
	}
	if err := writeNew(private, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	// Prove that the file can be opened again before anything relies on it.
	if _, _, err := open(private, password); err != nil {
		return fmt.Errorf("写入后无法读回私钥: %w", err)
	}
	if err := publish(k, keysPath); err != nil {
		return err
	}
	fmt.Fprintf(t.out, "已生成 %s %s\n私钥（已加密）：%s\n公钥已写入：%s\n", name, k.ID(), private, keysPath)
	return nil
}

// unpublished returns the text of the list of keys, which has none of that name.
func unpublished(name, keysPath string) (string, error) {
	text, err := os.ReadFile(keysPath)
	if err != nil {
		return "", fmt.Errorf("请在仓库目录里运行: %w", err)
	}
	known, err := update.ParseReleaseKeys(string(text))
	if err != nil {
		return "", err
	}
	for _, k := range known {
		if k.Name == name {
			return "", fmt.Errorf("%s 里已经有 %s 的公钥，不会覆盖", keysPath, name)
		}
	}
	return string(text), nil
}

// publish adds a public key. The main key comes first, whichever was made first.
func publish(k update.ReleaseKey, keysPath string) error {
	text, err := unpublished(k.Name, keysPath)
	if err != nil {
		return err
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	known, _ := update.ParseReleaseKeys(text)
	if k.Name == "main" && len(known) > 0 {
		text = strings.Replace(text, known[0].String(), k.String()+"\n"+known[0].String(), 1)
	} else {
		text += k.String() + "\n"
	}
	if _, err := update.ParseReleaseKeys(text); err != nil {
		return err
	}
	tmp := keysPath + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, keysPath)
}

// repository returns the checkout that contains p, if any.
func repository(p string) string {
	dir, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	for parent := filepath.Dir(dir); parent != dir; parent = filepath.Dir(dir) {
		dir = parent
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
	}
	return ""
}

func writeNew(p string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

func open(private, password string) (update.ReleaseKey, ed25519.PrivateKey, error) {
	var none update.ReleaseKey
	raw, err := os.ReadFile(private)
	if err != nil {
		return none, nil, err
	}
	var f keyFile
	if json.Unmarshal(raw, &f) != nil || f.Format != keyFormat || f.Rounds < 100_000 || f.Rounds > 100_000_000 || len(f.Nonce) != 12 {
		return none, nil, errors.New("不是 accts-sign 生成的私钥文件")
	}
	pub, err := update.ParseReleaseKeys(f.Public)
	if err != nil || len(pub) != 1 {
		return none, nil, errors.New("私钥文件里的公钥无效")
	}
	aead, err := sealer(password, f.Salt, f.Rounds)
	if err != nil {
		return none, nil, err
	}
	seed, err := aead.Open(nil, f.Nonce, f.Sealed, []byte(f.Public))
	if err != nil || len(seed) != ed25519.SeedSize {
		return none, nil, errors.New("口令不正确，或私钥文件已损坏")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if !pub[0].Public.Equal(priv.Public()) {
		return none, nil, errors.New("私钥与公钥不符")
	}
	return pub[0], priv, nil
}

// unlock opens a key and makes sure that clients built from this source trust it.
func (t tool) unlock(private string) (update.ReleaseKey, ed25519.PrivateKey, error) {
	if t.keysErr != nil {
		return update.ReleaseKey{}, nil, t.keysErr
	}
	password, err := t.password(fmt.Sprintf("%s 的口令：", filepath.Base(private)))
	if err != nil {
		return update.ReleaseKey{}, nil, err
	}
	k, priv, err := open(private, password)
	if err != nil {
		return k, nil, err
	}
	for _, known := range t.keys {
		if known.ID() == k.ID() {
			return known, priv, nil
		}
	}
	return k, nil, errors.New("这把私钥不在本源码内置的公钥里，用它签名的版本不会被安装")
}

func (t tool) sign(private, dir string) error {
	payload, r, name, err := pending(dir)
	if err != nil {
		return err
	}
	if err := checkObjects(dir, r); err != nil {
		return err
	}
	t.describe(r)
	answer, err := t.confirm(fmt.Sprintf("要签名请输入版本号 %s：", r.Version))
	if err != nil {
		return err
	}
	if strings.TrimSpace(answer) != r.Version {
		return errors.New("版本号不一致，没有签名")
	}
	k, priv, err := t.unlock(private)
	if err != nil {
		return err
	}
	signed, err := update.SignRelease(payload, priv)
	if err != nil {
		return err
	}
	if _, err := update.OpenRelease(signed, t.keys); err != nil {
		return err
	}
	out := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := writeNew(out, signed, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(t.out, "已用 %s %s 签名：%s\n", k.Name, k.ID(), out)
	return nil
}

func (t tool) verify(dir string) error {
	if t.keysErr != nil {
		return t.keysErr
	}
	payload, want, name, err := pending(dir)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	r, err := update.OpenRelease(raw, t.keys)
	if err != nil {
		return err
	}
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(want)
	if string(a) != string(b) || !strings.Contains(string(raw), `"payload"`) || len(payload) == 0 {
		return errors.New("签名的内容和这次构建不一致")
	}
	if err := checkObjects(dir, r); err != nil {
		return err
	}
	t.describe(r)
	fmt.Fprintln(t.out, "签名和文件都正确")
	return nil
}

// pending finds the one description that accts-release has left in dir.
func pending(dir string) ([]byte, *update.Release, string, error) {
	found, err := filepath.Glob(filepath.Join(dir, "release-*.json"))
	if err != nil {
		return nil, nil, "", err
	}
	if len(found) != 1 {
		return nil, nil, "", fmt.Errorf("%s 里应当正好有一个 release-<构建号>.json，找到 %d 个", dir, len(found))
	}
	payload, err := os.ReadFile(found[0])
	if err != nil {
		return nil, nil, "", err
	}
	var r update.Release
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, nil, "", err
	}
	if err := r.Validate(); err != nil {
		return nil, nil, "", err
	}
	if filepath.Base(found[0]) != fmt.Sprintf("release-%d.json", r.Build) {
		return nil, nil, "", errors.New("文件名与构建号不符")
	}
	return payload, &r, filepath.Join("signed", fmt.Sprintf("%d.json", r.Build)), nil
}

func checkObjects(dir string, r *update.Release) error {
	for _, o := range r.Objects() {
		sum, size, err := update.HashFile(filepath.Join(dir, filepath.FromSlash(o.Name)))
		if err != nil {
			return err
		}
		if sum != o.SHA256 || size != o.Size {
			return fmt.Errorf("%s 与发布信息不符", o.Name)
		}
	}
	return nil
}

func (t tool) describe(r *update.Release) {
	fmt.Fprintf(t.out, "Oliver ACCTS %s（构建 %d）\n说明：%s\n", r.Version, r.Build, r.Notes)
	if r.MinBuild > 0 {
		fmt.Fprintf(t.out, "可直接升级的最低构建号：%d\n", r.MinBuild)
	}
	show := func(name string, b *update.BundleRelease) {
		if b == nil {
			return
		}
		fmt.Fprintf(t.out, "%s：%d 个文件，%d 个增量\n", name, len(b.Files), len(b.Deltas))
		files := append([]update.FileArtifact(nil), b.Files...)
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		for _, f := range files {
			fmt.Fprintf(t.out, "  %.16s  %s\n", f.SHA256, f.Path)
		}
	}
	show("Mac", r.MacOS)
	show("Windows x64", r.Windows["amd64"])
	show("Windows ARM64", r.Windows["arm64"])
}

// ask talks to the terminal itself, not to whatever standard input is.
func ask(prompt string, hidden bool) (string, error) {
	tty, err := os.OpenFile(terminal, os.O_RDWR, 0)
	if err != nil {
		return "", errors.New("需要在终端里由本人输入")
	}
	defer tty.Close()
	if hidden {
		restore, err := hideEcho(tty)
		if err != nil {
			return "", errors.New("需要在终端里由本人输入")
		}
		defer func() { _ = restore(); fmt.Fprintln(tty) }()
	}
	fmt.Fprint(tty, prompt)
	line, err := bufio.NewReader(io.LimitReader(tty, 4096)).ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
