package appinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// The Codex command line comes from the same place, and into the same folders, as
// with OpenAI's own installer (https://chatgpt.com/codex/install.sh), so that
// `codex update` goes on from there. That script itself is not used: it cannot
// tell how far it is, nor go on after a broken connection.
const (
	codexName     = "Codex CLI"
	codexChannel  = "https://releases.openai.com/codex/channels/latest"
	codexReleases = "https://releases.openai.com/codex/releases/"
	codexPage     = "https://learn.chatgpt.com/docs/codex/cli"

	codexLeast    = 20 << 20
	codexMost     = 1 << 30
	codexUnpacked = 3 << 30     // what an archive may contain at most
	codexRoom     = 1 << 30     // what it needs, and some air
	codexAnswer   = time.Minute // a new program is searched for viruses first
)

// codexFiles are the names inside a release.
type codexFiles struct{ target, exe string }

func (f codexFiles) entry() string { return "bin/codex" + f.exe }

type codexPlacer struct {
	dir     string // of this program, for the journal
	home    string // the folder of Codex, usually ~/.codex
	bin     string // where the command goes
	files   codexFiles
	version string
	sum     string

	client  *http.Client
	channel string
	verify  func(ctx context.Context, program, name string) error // name is the one inside a release
	answer  func(ctx context.Context, program string) (version string, err error)
	link    func(target, path string) error
	plan    func(ctx context.Context, bin string) (*pathEdit, error)
	find    func() Found
	step    func(string) error // in tests, before each change
}

// NewCodexJob installs the Codex command line. It keeps unfinished downloads in
// dir, which belongs to it alone.
func NewCodexJob(dir string) *Job {
	j, _ := newCodex(dir)
	return j
}

func codexHome() string {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if user, err := os.UserHomeDir(); home == "" && err == nil {
		home = filepath.Join(user, ".codex")
	}
	return home
}

func newCodex(dir string) (*Job, *codexPlacer) {
	c := &codexPlacer{dir: dir, home: codexHome(), bin: codexBin(), files: codexHere(), client: downloadClient(), channel: codexChannel,
		verify: officialProgram, answer: codexVersion, link: linkFolderOrFile, plan: planPath, find: FindCodex}
	j := &Job{name: codexName, system: runtime.GOOS, direct: true, page: codexPage, general: codexPage, other: "打开官方说明",
		Running: func() bool { return false }, place: c.install, sweep: c.sweep, find: FindCodex, another: func() bool { return false },
		fits: func() bool { return c.files.target != "" && filepath.IsAbs(c.home) && filepath.IsAbs(c.bin) },
		now:  time.Now, firstRun: firstStart}
	d := &download{dir: dir, name: "codex.tar.gz", client: downloadClient(), least: codexLeast, most: codexMost,
		stall: downloadStall, pause: time.Second, room: func(remaining int64) error {
			return errors.Join(enoughSpace(dir, remaining+codexRoom), enoughSpace(c.home, codexRoom))
		}}
	j.ready = c.ready
	d.resolve = func(ctx context.Context) error {
		address, err := c.resolve(ctx)
		if err == nil {
			d.url = address
		}
		return err
	}
	j.image = d
	return j, c
}

// errLocked says what this user may not write to.
type errLocked struct {
	path string
	err  error
}

func (e errLocked) Error() string { return "cannot write to " + e.path + ": " + e.err.Error() }
func (e errLocked) Unwrap() error { return e.err }

// errInWay names something that only its owner can judge.
type errInWay struct{ path string }

func (e errInWay) Error() string { return errTaken.Error() + ": " + e.path }
func (e errInWay) Unwrap() error { return errTaken }

var plainVersion = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,6}){2}$`)

// ready finds out what would stop the installation before anybody waits for the
// download.
func (c *codexPlacer) ready(ctx context.Context) error {
	if err := c.tidy(ctx, 0); err != nil && !errors.Is(err, errBusy) {
		return err
	}
	if _, err := c.plan(ctx, c.bin); err != nil {
		return err
	}
	if f := c.find(); f.State != Missing { // The shell may have known one.
		return errTaken
	}
	if err := c.prepare(&journal{}); err != nil { // The version is not known yet, so this leaves out its folder.
		return err
	}
	for _, p := range []string{filepath.Join(c.root(), "releases"), c.bin} {
		if err := writable(p); err != nil {
			return err
		}
	}
	return nil
}

// resolve asks for the newest version and returns the address of its archive.
func (c *codexPlacer) resolve(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.channel, nil)
	if err != nil {
		return "", err
	}
	res, err := c.client.Do(req)
	if err != nil {
		if errors.Is(err, errRefused) {
			return "", err
		}
		return "", fmt.Errorf("%w: %w", errOffline, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		if res.StatusCode >= 500 || res.StatusCode == http.StatusOK || res.StatusCode == http.StatusTooManyRequests {
			return "", fmt.Errorf("%w: status %d", errOffline, res.StatusCode)
		}
		return "", fmt.Errorf("%w: status %d", errRefused, res.StatusCode)
	}
	var latest struct {
		Tag    string `json:"tag_name"`
		Assets []struct{ Name, Digest string }
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&latest); err != nil {
		return "", fmt.Errorf("%w: %w", errOffline, err)
	}
	version, ok := strings.CutPrefix(latest.Tag, "rust-v")
	if !ok || !plainVersion.MatchString(version) {
		return "", fmt.Errorf("%w: version %q", errRefused, latest.Tag)
	}
	name := "codex-package-" + c.files.target + ".tar.gz"
	for _, a := range latest.Assets {
		sum, ok := strings.CutPrefix(a.Digest, "sha256:")
		if raw, err := hex.DecodeString(sum); a.Name == name && ok && err == nil && len(raw) == sha256.Size {
			c.version, c.sum = version, strings.ToLower(sum)
			return codexReleases + version + "/" + name, nil
		}
	}
	return "", fmt.Errorf("%w: no %s in %s", errRefused, name, latest.Tag)
}

func standalone(home string) string    { return filepath.Join(home, "packages", "standalone") }
func (c *codexPlacer) root() string    { return standalone(c.home) }
func (c *codexPlacer) journal() string { return filepath.Join(c.dir, "codex.json") }

func (c *codexPlacer) before(step string) error {
	if c.step == nil {
		return nil
	}
	return c.step(step)
}

// install unpacks a downloaded archive and makes the command available. Whatever
// goes wrong, it takes back all it has done.
func (c *codexPlacer) install(ctx context.Context, archive string) (found Found, err error) {
	if err := c.tidy(ctx, lockWait); err != nil {
		return Found{}, err
	}
	if c.sum == "" {
		return Found{}, errors.New("the version is not known")
	}
	if err := checkSum(ctx, archive, c.sum); err != nil {
		return Found{}, err
	}
	path, err := c.plan(ctx, c.bin)
	if err != nil {
		return Found{}, err
	}
	j := &journal{Mark: newMark()}
	c.name(j)
	j.Dirs = newFolders(append([]string{c.lockFile(), j.Release}, linkPaths(j.Links)...))
	if err := c.write(j); err != nil {
		return Found{}, err
	}
	unlock := func() {}
	defer func() { unlock() }()
	defer func() {
		if err != nil {
			c.undo(j, unlock, patience)
			if ctx.Err() != nil {
				err = ctx.Err()
			}
		}
	}()
	if err := os.MkdirAll(c.home, 0700); err != nil { // logins will be in there
		return Found{}, err
	}
	if err := os.MkdirAll(filepath.Dir(j.Release), 0755); err != nil {
		return Found{}, err
	}
	free, isNew, err := c.lock(ctx, lockWait)
	if err != nil {
		return Found{}, err
	}
	if unlock = free; isNew {
		if err := j.note(c.lockFile(), c.lockFile()); err != nil {
			return Found{}, err
		}
	}
	if err := c.prepare(j); err != nil {
		return Found{}, err
	}
	j.Path = path
	if err := c.write(j); err != nil {
		return Found{}, err
	}
	if err := c.unpack(ctx, archive, j.Staging); err != nil {
		return Found{}, err
	}
	if err := c.check(ctx, j.Staging); err != nil {
		return Found{}, err
	}
	if err := errors.Join(completeRelease(j.Staging), writeSynced(filepath.Join(j.Staging, markFile), []byte(j.Mark), 0644)); err != nil {
		return Found{}, err
	}
	if err := c.spares(j); err != nil {
		return Found{}, err
	}
	// Somebody may have installed it in the meantime.
	if f := c.find(); f.State != Missing {
		return Found{}, errTaken
	}
	if err := errors.Join(c.before("release"), ctx.Err()); err != nil {
		return Found{}, err
	}
	for _, p := range j.Aside {
		if err := c.before("aside"); err != nil {
			return Found{}, err
		}
		if err := move(patience, p, j.saved(p)); err != nil {
			return Found{}, err
		}
	}
	if err := move(patience, j.Staging, j.Release); err != nil {
		return Found{}, err
	}
	for _, l := range j.Links {
		if err := c.before("link"); err != nil {
			return Found{}, err
		}
		if err := move(patience, j.spare(l.Path), l.Path); err != nil {
			return Found{}, err
		}
	}
	if j.History != "" {
		if err := c.before("history"); err != nil {
			return Found{}, err
		}
		text, err := selection(filepath.Base(j.Release), j.Previous, j.Links[0].Path)
		if err != nil {
			return Found{}, err
		}
		if err := errors.Join(j.spareFile(j.History, text), c.write(j)); err != nil {
			return Found{}, err
		}
		if err := move(patience, j.spare(j.History), j.History); err != nil {
			return Found{}, err
		}
	}
	if err := c.before("marker"); err != nil {
		return Found{}, err
	}
	if err := move(patience, j.spare(j.Marker), j.Marker); err != nil {
		return Found{}, err
	}
	if err := c.before("path"); err != nil {
		return Found{}, err
	}
	if path != nil {
		if err := path.apply(); err != nil {
			return Found{}, err
		}
	}
	command := filepath.Join(c.bin, "codex"+c.files.exe)
	if _, err := os.Stat(command); err != nil {
		return Found{}, err
	}
	if err := errors.Join(c.before("done"), ctx.Err()); err != nil {
		return Found{}, err
	}
	done := *j
	done.Done = true
	if err := c.write(&done); err != nil {
		return Found{}, err
	}
	// From here on it is installed.
	c.finish(&done)
	return Found{State: Installed, Name: codexName, Version: c.version, Path: command}, nil
}

// check makes sure that this is the version that was asked for, that OpenAI has
// signed its programs, and that it runs here.
func (c *codexPlacer) check(ctx context.Context, dir string) error {
	var about struct {
		Layout                      int `json:"layoutVersion"`
		Version, Target, Entrypoint string
	}
	raw, err := os.ReadFile(filepath.Join(dir, "codex-package.json"))
	if err != nil {
		return fmt.Errorf("%w: %w", errBroken, err)
	}
	if json.Unmarshal(raw, &about) != nil || about.Layout != 1 || about.Version != c.version || about.Target != c.files.target || about.Entrypoint != c.files.entry() {
		return fmt.Errorf("%w: %s", errBroken, raw)
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if runs, err := isProgram(p, name); err != nil || !runs {
			return err
		}
		return c.verify(ctx, p, name)
	})
	if err != nil {
		return err
	}
	got, err := c.answer(ctx, filepath.Join(dir, filepath.FromSlash(c.files.entry())))
	if err != nil {
		return err
	}
	if got != c.version {
		return fmt.Errorf("%w: it calls itself %q", errBroken, got)
	}
	return nil
}

// isProgram errs on the side of a program: whatever is where programs belong is
// one, and so is what the system would run or load elsewhere.
func isProgram(p, name string) (bool, error) {
	switch path.Base(path.Dir(name)) {
	case "bin", "codex-path":
		return true, nil
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".exe", ".dll", ".dylib", ".so", ".cmd", ".bat", ".ps1", ".sh":
		return true, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false, err
	}
	switch head = head[:n]; string(head) {
	case "\xcf\xfa\xed\xfe", "\xce\xfa\xed\xfe", "\xfe\xed\xfa\xcf", "\xfe\xed\xfa\xce", "\xca\xfe\xba\xbe", "\xca\xfe\xba\xbf": // Mach-O
		return true, nil
	}
	return bytes.HasPrefix(head, []byte("MZ")) || bytes.HasPrefix(head, []byte("#!")), nil
}

// unpack only takes files and folders below dir.
func (c *codexPlacer) unpack(ctx context.Context, archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%w: %w", errBroken, err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tr, left := tar.NewReader(zr), int64(codexUnpacked)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errBroken, err)
		}
		name := filepath.FromSlash(strings.TrimSuffix(h.Name, "/"))
		if left -= h.Size; !filepath.IsLocal(name) || h.Size < 0 || left < 0 {
			return fmt.Errorf("%w: %q", errBroken, h.Name)
		}
		p := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(p, 0755)
		case tar.TypeReg:
			mode := os.FileMode(0644)
			if h.Mode&0100 != 0 {
				mode = 0755
			}
			err = unpackFile(ctx, tr, p, mode, h.Size)
		default:
			err = fmt.Errorf("%w: %q is a special file", errBroken, h.Name)
		}
		if err != nil {
			return err
		}
	}
}

func unpackFile(ctx context.Context, from io.Reader, p string, mode os.FileMode, size int64) (err error) {
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	buf := make([]byte, 1<<20)
	for left := size; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(from, buf[:min(int64(len(buf)), left)])
		if _, err := f.Write(buf[:n]); err != nil {
			if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
				return errSpace{codexRoom}
			}
			return err
		}
		if left -= int64(n); err != nil {
			return fmt.Errorf("%w: %w", errBroken, err)
		}
	}
	return f.Sync() // Once it counts as installed, a power cut must not empty it.
}

func checkSum(ctx context.Context, file, want string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h, buf := sha256.New(), make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%w: sum %s, not %s", errBroken, got, want)
	}
	return nil
}

func linkPaths(links []link) (paths []string) {
	for _, l := range links {
		paths = append(paths, l.Path)
	}
	return paths
}

// newFolders lists the folders that have to be made for some paths, outer ones
// first.
func newFolders(paths []string) (dirs []string) {
	seen := map[string]bool{}
	for _, p := range paths {
		var chain []string
		for dir := filepath.Dir(p); filepath.Dir(dir) != dir && !seen[dir]; dir = filepath.Dir(dir) {
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				break
			}
			seen[dir] = true
			chain = append(chain, dir)
		}
		for i := len(chain) - 1; i >= 0; i-- {
			dirs = append(dirs, chain[i])
		}
	}
	return dirs
}

// renameFolder does not replace anything.
func renameFolder(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%w: %s", errTaken, to)
	}
	return os.Rename(from, to)
}

// patiently tries again while something still has the new files open, which on
// Windows is usually the search for viruses.
func patiently(patience time.Duration, do func() error) (err error) {
	for end := time.Now().Add(patience); ; {
		if err = do(); err == nil || runtime.GOOS != "windows" || errors.Is(err, os.ErrNotExist) || errors.Is(err, errTaken) {
			return err
		}
		if time.Now().After(end) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// codexVersion starts the program once. It must not write into the real folder of
// Codex.
func codexVersion(ctx context.Context, program string) (string, error) {
	home, err := os.MkdirTemp("", "accts-version-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(ctx, codexAnswer)
	defer cancel()
	cmd := quietCommand(ctx, program, "--version")
	cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("codex --version: %w", err)
	}
	words := strings.Fields(string(out))
	if len(words) == 0 {
		return "", nil
	}
	return words[len(words)-1], nil
}
