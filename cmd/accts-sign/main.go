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
// A password is read from the terminal, never from an argument or the
// environment. With -keychain, on macOS, the everyday key gets a random password
// that only the login keychain knows. Signing then asks nothing, but -version and
// -build have to name the release:
//
//	accts-sign sign -private <file> -dir <release> -keychain -version 0.7.0 -build 700
//
// See docs/auto-update/keys.md for who signs, and what that gives up.
package main

import (
	"bufio"
	"bytes"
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
	"time"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

const (
	keyFormat   = "oliver-accts-release-key-v1"
	keyRounds   = 1_000_000
	minPassword = 12
	keysFile    = "internal/update/release_keys.txt"
	// signedLog lies next to the private key and gets a line per signature: when,
	// version, build, digest of what was signed, and the key.
	signedLog = "signed.log"
)

type tool struct {
	out      io.Writer
	password func(prompt string) (string, error)
	confirm  func(prompt string) (string, error)
	keychain keychain // nil = not on this system
	keys     []update.ReleaseKey
	keysErr  error
}

func main() {
	t := tool{out: os.Stdout, password: func(p string) (string, error) { return ask(p, true) }, confirm: func(p string) (string, error) { return ask(p, false) },
		keychain: systemKeychain(), keys: update.BuiltinKeys(), keysErr: update.CheckBuiltinKeys()}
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
	useKeychain := fs.Bool("keychain", false, "口令由 macOS 登录钥匙串保管，不需要输入")
	replace := fs.Bool("replace", false, "keygen、adopt：替换已有的同名公钥，仅限从没发布过的公钥")
	version := fs.String("version", "", "sign：要签名的版本号，与发布信息不同时拒绝")
	previous := fs.String("prev-dir", "", "sign、verify：accts-release 打包增量时用的旧版本目录，有增量时必须指定")
	build := fs.Int("build", 0, "sign：要签名的构建号，与发布信息不同时拒绝")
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
	if *useKeychain && t.keychain == nil {
		return errors.New("钥匙串只能在 macOS 上使用")
	}
	if *replace && args[0] != "keygen" && args[0] != "adopt" || *previous != "" && args[0] != "sign" && args[0] != "verify" || (*version != "" || *build != 0) && args[0] != "sign" {
		return errors.New("-replace 只用于 keygen 和 adopt，-version 和 -build 只用于 sign，-prev-dir 只用于 sign 和 verify")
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
		return t.keygen(*name, *private, *keys, *useKeychain, *replace)
	case "adopt":
		// keygen was interrupted after it had written the private key.
		if err := need(*private, "private"); err != nil {
			return err
		}
		var old update.ReleaseKey
		if *replace {
			var err error
			old, err = published("main", *keys, true)
			if err != nil {
				return err
			}
		}
		before, err := os.ReadFile(*private)
		if err != nil {
			return err
		}
		k, _, err := t.open(*private, *useKeychain)
		if err != nil {
			return err
		}
		if *replace && k.Name != "main" {
			return errors.New("只有日常公钥可以直接替换")
		}
		unlock, err := lockFile(*keys)
		if err != nil {
			return fmt.Errorf("请在仓库目录里运行: %w", err)
		}
		defer unlock()
		// A failed keygen can withdraw its private file while adopt waits
		// for the public list. Never publish that file after its rollback.
		after, err := os.ReadFile(*private)
		if err != nil {
			return err
		}
		if !bytes.Equal(before, after) {
			return errors.New("私钥刚被另一个进程换过，没有改动")
		}
		if *replace {
			now, err := published(k.Name, *keys, true)
			if err != nil {
				return err
			}
			if now.ID() != old.ID() {
				return fmt.Errorf("%s 的公钥刚被另一个进程换过，没有改动", k.Name)
			}
		}
		if err := publish(k, *keys, *replace); err != nil {
			return err
		}
		fmt.Fprintf(t.out, "公钥 %s %s 已写入：%s\n", k.Name, k.ID(), *keys)
		return nil
	case "check":
		if err := need(*private, "private"); err != nil {
			return err
		}
		k, _, err := t.unlock(*private, *useKeychain)
		if err != nil {
			return err
		}
		fmt.Fprintf(t.out, "口令正确，可以使用：%s %s\n", k.Name, k.ID())
		return nil
	case "sign":
		if err := errors.Join(need(*private, "private"), need(*dir, "dir")); err != nil {
			return err
		}
		if *useKeychain && (*version == "" || *build == 0) {
			return errors.New("用钥匙串签名时必须指定 -version 和 -build")
		}
		return t.sign(*private, *dir, *previous, *useKeychain, *version, *build)
	case "verify":
		if err := need(*dir, "dir"); err != nil {
			return err
		}
		return t.verify(*dir, *previous)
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
	// Keychain names the item with the password, if the login keychain keeps it.
	Keychain string `json:"keychain,omitempty"`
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

func (t tool) keygen(name, private, keysPath string, inKeychain, replace bool) (err error) {
	if name != "main" && name != "backup" {
		return errors.New("-name 只能是 main（日常）或 backup（备用）")
	}
	if name != "main" && (inKeychain || replace) {
		return errors.New("备用密钥的口令由本人保管，不能存进钥匙串，也不能直接替换")
	}
	old, err := published(name, keysPath, replace)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s 已经存在，不会覆盖。如果上次在写入公钥之前中断，请用 adopt 补上", private)
	}
	if repo := repository(private); repo != "" {
		return fmt.Errorf("私钥不能放在代码仓库 %s 里", repo)
	}
	f := keyFile{Format: keyFormat, Name: name, Rounds: keyRounds, Salt: make([]byte, 16), Nonce: make([]byte, 12)}
	var password string
	if inKeychain {
		f.Keychain, password = newKeychainItem()
	} else if password, err = t.choosePassword(name); err != nil {
		return err
	}
	// From here on nobody else may change the list. What was there before must
	// still be there: another process may have made a key in the meantime.
	unlock, err := lockFile(keysPath)
	if err != nil {
		return err
	}
	defer unlock()
	if now, err := published(name, keysPath, replace); err != nil {
		return err
	} else if replace && now.ID() != old.ID() {
		return fmt.Errorf("%s 的公钥刚被另一个进程换过，没有改动", name)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	k := update.ReleaseKey{Name: name, Public: pub}
	f.Public = k.String()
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
	if inKeychain {
		// Nobody knows this password. Without the keychain the file is useless,
		// so a failure leaves neither of them behind.
		written := false
		defer func() {
			if err != nil {
				_ = t.keychain.remove(f.Keychain)
				if written {
					_ = os.Remove(private)
				}
			}
		}()
		if err := t.keychain.store(f.Keychain, password); err != nil {
			return err
		}
		if err := writeWhole(private, append(raw, '\n'), 0o600, false); err != nil {
			return err
		}
		written = true
	} else if err := writeWhole(private, append(raw, '\n'), 0o600, false); err != nil {
		return err
	}
	// Prove that the file can be opened again before anything relies on it.
	if inKeychain {
		_, _, err = t.open(private, true)
	} else {
		_, _, err = open(private, password)
	}
	if err != nil {
		return fmt.Errorf("写入后无法读回私钥: %w", err)
	}
	if err := publish(k, keysPath, replace); err != nil {
		return err
	}
	fmt.Fprintf(t.out, "已生成 %s %s\n私钥（已加密）：%s\n公钥已写入：%s\n", name, k.ID(), private, keysPath)
	if inKeychain {
		fmt.Fprintln(t.out, "口令随机生成，只存在这台 Mac 的登录钥匙串里")
	}
	if replace {
		fmt.Fprintf(t.out, "原来的公钥 %s 已被替换。已经发布过的客户端不会信任新的公钥\n", old.ID())
	}
	return nil
}

func (t tool) choosePassword(name string) (string, error) {
	password, err := t.password(fmt.Sprintf("为 %s 设置口令（至少 %d 个字符）：", name, minPassword))
	if err != nil {
		return "", err
	}
	if utf8.RuneCountInString(password) < minPassword {
		return "", fmt.Errorf("口令至少 %d 个字符", minPassword)
	}
	again, err := t.password("再输入一次：")
	if err != nil {
		return "", err
	}
	if again != password {
		return "", errors.New("两次输入的口令不一致")
	}
	return password, nil
}

// published returns the public key that the list has under a name. It must be
// there to be replaced, and must not be there otherwise.
func published(name, keysPath string, replace bool) (update.ReleaseKey, error) {
	known, _, err := readKeys(keysPath)
	if err != nil {
		return update.ReleaseKey{}, err
	}
	for _, k := range known {
		if k.Name == name {
			if !replace {
				return k, fmt.Errorf("%s 里已经有 %s 的公钥，不会覆盖", keysPath, name)
			}
			return k, nil
		}
	}
	if replace {
		return update.ReleaseKey{}, fmt.Errorf("%s 里没有 %s 的公钥可以替换", keysPath, name)
	}
	return update.ReleaseKey{}, nil
}

func readKeys(keysPath string) ([]update.ReleaseKey, string, error) {
	text, err := os.ReadFile(keysPath)
	if err != nil {
		return nil, "", fmt.Errorf("请在仓库目录里运行: %w", err)
	}
	known, err := update.ParseReleaseKeys(string(text))
	return known, string(text), err
}

// publish adds a public key, or puts it in the line of the one it replaces. The
// main key comes first, whichever was made first.
func publish(k update.ReleaseKey, keysPath string, replace bool) error {
	old, err := published(k.Name, keysPath, replace)
	if err != nil {
		return err
	}
	known, text, err := readKeys(keysPath)
	if err != nil {
		return err
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	switch {
	case replace:
		if strings.Count(text, old.String()+"\n") != 1 {
			return fmt.Errorf("%s 里 %s 那一行的写法不同，没有替换", keysPath, k.Name)
		}
		text = strings.Replace(text, old.String()+"\n", k.String()+"\n", 1)
	case k.Name == "main" && len(known) > 0:
		text = strings.Replace(text, known[0].String(), k.String()+"\n"+known[0].String(), 1)
	default:
		text += k.String() + "\n"
	}
	if _, err := update.ParseReleaseKeys(text); err != nil {
		return err
	}
	return writeWhole(keysPath, []byte(text), 0o644, true)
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

func readPrivate(private string) (keyFile, error) {
	var f keyFile
	raw, err := os.ReadFile(private)
	if err != nil {
		return f, err
	}
	if json.Unmarshal(raw, &f) != nil || f.Format != keyFormat || f.Rounds < 100_000 || f.Rounds > 100_000_000 || len(f.Nonce) != 12 {
		return f, errors.New("不是 accts-sign 生成的私钥文件")
	}
	return f, nil
}

// open asks for the password, or takes it from the keychain. It never does the
// one because the other has failed.
func (t tool) open(private string, inKeychain bool) (update.ReleaseKey, ed25519.PrivateKey, error) {
	f, err := readPrivate(private)
	if err != nil {
		return update.ReleaseKey{}, nil, err
	}
	var password string
	switch {
	case inKeychain && f.Keychain == "":
		err = errors.New("这把私钥的口令不在钥匙串里，不能使用 -keychain")
	case inKeychain:
		password, err = t.keychain.load(f.Keychain)
	case f.Keychain != "":
		err = errors.New("这把私钥的口令只在钥匙串里，请使用 -keychain")
	default:
		password, err = t.password(fmt.Sprintf("%s 的口令：", filepath.Base(private)))
	}
	if err != nil {
		return update.ReleaseKey{}, nil, err
	}
	return open(private, password)
}

func open(private, password string) (update.ReleaseKey, ed25519.PrivateKey, error) {
	var none update.ReleaseKey
	f, err := readPrivate(private)
	if err != nil {
		return none, nil, err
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
func (t tool) unlock(private string, inKeychain bool) (update.ReleaseKey, ed25519.PrivateKey, error) {
	if t.keysErr != nil {
		return update.ReleaseKey{}, nil, t.keysErr
	}
	k, priv, err := t.open(private, inKeychain)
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

func (t tool) sign(private, dir, previous string, inKeychain bool, version string, build int) error {
	payload, r, name, err := pending(dir)
	if err != nil {
		return err
	}
	if version != "" && version != r.Version || build != 0 && build != r.Build {
		return fmt.Errorf("要签名的是 %s（构建 %d），目录里是 %s（构建 %d），没有签名", version, build, r.Version, r.Build)
	}
	out := filepath.Join(dir, name)
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s 已经存在，不会覆盖", out)
	}
	if err := errors.Join(t.keysErr, checkObjects(dir, r)); err != nil {
		return err
	}
	if err := t.checkContents(dir, previous, r); err != nil {
		return err
	}
	t.describe(r)
	if !inKeychain {
		answer, err := t.confirm(fmt.Sprintf("要签名请输入版本号 %s：", r.Version))
		if err != nil {
			return err
		}
		if strings.TrimSpace(answer) != r.Version {
			return errors.New("版本号不一致，没有签名")
		}
	}
	k, priv, err := t.unlock(private, inKeychain)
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
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	// No signature without a trace of it.
	record, err := os.OpenFile(filepath.Join(filepath.Dir(private), signedLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法写入签名记录，没有签名: %w", err)
	}
	defer record.Close()
	if err := writeWhole(out, signed, 0o644, false); err != nil {
		return err
	}
	_, err = fmt.Fprintf(record, "%s %s %d sha256:%x %s\n", time.Now().UTC().Format(time.RFC3339), r.Version, r.Build, sha256.Sum256(payload), k.ID())
	if err = errors.Join(err, record.Sync()); err != nil {
		return errors.Join(fmt.Errorf("无法写入签名记录，签名已撤回: %w", err), os.Remove(out))
	}
	fmt.Fprintf(t.out, "已用 %s %s 签名：%s\n", k.Name, k.ID(), out)
	return nil
}

func (t tool) verify(dir, previous string) error {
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
	if err := errors.Join(t.keysErr, checkObjects(dir, r)); err != nil {
		return err
	}
	if err := t.checkContents(dir, previous, r); err != nil {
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
