package appinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type entry struct {
	name, text string
	kind       byte
}

func pack(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(e.text))}
		if strings.HasPrefix(e.name, "bin/") {
			h.Mode = 0755
		}
		if e.kind != 0 {
			h.Typeflag, h.Size, h.Linkname, e.text = e.kind, 0, e.text, ""
		}
		if err := errors.Join(tw.WriteHeader(h), func() error { _, err := tw.Write([]byte(e.text)); return err }()); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const aboutCodex = `{"layoutVersion":1,"version":"1.2.3","target":"here","entrypoint":"bin/codex"}`

func goodPackage(t *testing.T) []byte {
	return pack(t, entry{"bin/", "", tar.TypeDir}, entry{"bin/codex", "program", 0}, entry{"bin/codex-code-mode-host", "helper", 0},
		entry{"codex-package.json", aboutCodex, 0}, entry{"codex-path/rg", "rg", 0})
}

// bench is a home folder in which everything can go wrong.
type bench struct {
	*codexPlacer
	t       *testing.T
	home    string
	archive string
	taken   bool
}

func newBench(t *testing.T, data []byte) *bench {
	t.Helper()
	home := t.TempDir()
	b := &bench{t: t, home: home, archive: filepath.Join(home, "cache", "codex.tar.gz")}
	for p, text := range map[string]string{
		b.archive:                                    string(data),
		filepath.Join(home, ".zprofile"):             "export A=1",
		filepath.Join(home, ".codex", "auth.json"):   "login",
		filepath.Join(home, ".codex", "config.toml"): "settings",
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0755), os.WriteFile(p, []byte(text), 0600)); err != nil {
			t.Fatal(err)
		}
	}
	b.codexPlacer = b.placer()
	if _, err := b.plan(t.Context(), b.bin); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *bench) placer() *codexPlacer {
	sum := func() string {
		raw, _ := os.ReadFile(b.archive)
		s := sha256.Sum256(raw)
		return hex.EncodeToString(s[:])
	}
	return &codexPlacer{dir: filepath.Join(b.home, "cache"), home: filepath.Join(b.home, ".codex"), bin: filepath.Join(b.home, "apps", "bin"),
		files: codexFiles{target: "here"}, version: "1.2.3", sum: sum(), link: linkFolderOrFile,
		verify: func(context.Context, string, string) error { return nil },
		answer: func(context.Context, string) (string, error) { return "1.2.3", nil },
		plan:   func(_ context.Context, bin string) (*pathEdit, error) { return benchPlan(b.home, bin) },
		find: func() Found {
			if b.taken || exists(filepath.Join(b.home, "apps", "bin", "codex")) {
				return Found{State: Installed, Path: "somewhere"}
			}
			return Found{State: Missing}
		}}
}

// tree lists all there is, with contents and where links lead.
func (b *bench) tree() (list []string) {
	b.t.Helper()
	err := filepath.WalkDir(b.home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(b.home, p)
		if to, err := os.Readlink(p); err == nil {
			list = append(list, name+" -> "+to)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			list = append(list, name+"/")
			return nil
		}
		if d.Name() == "install.lock" { // Windows lets nobody read it while it is locked.
			list = append(list, name)
			return nil
		}
		raw, err := os.ReadFile(p)
		list = append(list, name+" = "+string(raw))
		return err
	})
	if err != nil {
		b.t.Fatal(err)
	}
	return append(list, "PATH "+benchPath(b.home))
}

func (b *bench) same(before []string, when string) {
	b.t.Helper()
	if after := b.tree(); !slices.Equal(before, after) {
		b.t.Fatalf("%s: left behind\n%s\nbefore\n%s", when, strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}

func (b *bench) works() {
	b.t.Helper()
	for p, want := range map[string]string{
		filepath.Join("apps", "bin", "codex"):                                            "program",
		filepath.Join("apps", "bin", "codex-code-mode-host"):                             "helper",
		filepath.Join(".codex", "packages", "standalone", "current", "codex-path", "rg"): "rg",
		filepath.Join(".codex", "packages", "standalone", "auto-update-version"):         "1.2.3-here",
		filepath.Join(".codex", "auth.json"):                                             "login",
	} {
		if raw, err := os.ReadFile(filepath.Join(b.home, p)); err != nil || string(raw) != want {
			b.t.Fatalf("%s: %q %v", p, raw, err)
		}
	}
	if p := benchPath(b.home); !strings.Contains(p, filepath.Join("apps", "bin")) {
		b.t.Fatalf("PATH is %q", p)
	}
	if exists(b.journal()) {
		b.t.Fatal("the journal is still there")
	}
}

func TestCodexInstall(t *testing.T) {
	b := newBench(t, goodPackage(t))
	f, err := b.install(t.Context(), b.archive)
	if err != nil || f != (Found{State: Installed, Name: "Codex CLI", Version: "1.2.3", Path: filepath.Join(b.bin, "codex")}) {
		t.Fatal(f, err)
	}
	b.works()
	// Nothing of it is taken back later, and a second one does not touch it.
	before := b.tree()
	next := b.placer()
	next.sweep()
	b.same(before, "sweep")
	if _, err := next.install(t.Context(), b.archive); !errors.Is(err, errTaken) {
		t.Fatal(err)
	}
	b.same(before, "again")
}

var errHere = errors.New("it went wrong here")

// leftovers is what stays when somebody deletes the command, or the program that
// it leads to, by hand.
func (b *bench) leftovers() {
	b.t.Helper()
	old := filepath.Join(b.root(), "releases", "1.0.0-here")
	for p, text := range map[string]string{
		filepath.Join(old, "codex-package.json"):                  "old",
		filepath.Join(b.root(), "releases", "1.2.3-here", "half"): "broken",
		filepath.Join(b.root(), "auto-update-version"):            "1.0.0-here",
		filepath.Join(b.root(), "something-else"):                 "stays",
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0755), os.WriteFile(p, []byte(text), 0644)); err != nil {
			b.t.Fatal(err)
		}
	}
	current := filepath.Join(b.root(), "current")
	links := append([]link{{current, old}}, codexLinks(b.bin, current)...)
	for _, l := range links {
		if err := errors.Join(os.MkdirAll(filepath.Dir(l.Path), 0755), b.link(l.Target, l.Path)); err != nil {
			b.t.Fatal(err)
		}
	}
	if keepsHistory {
		text, err := selection("1.0.0-here", "", current)
		if err = errors.Join(err, os.WriteFile(filepath.Join(b.root(), "selection-history"), []byte(text), 0644)); err != nil {
			b.t.Fatal(err)
		}
	}
}

func TestCodexTakesOverLeftovers(t *testing.T) {
	t.Run("new", func(t *testing.T) { takesOver(t, false) })
	t.Run("old", func(t *testing.T) { takesOver(t, true) })
}

func takesOver(t *testing.T, oldLayout bool) {
	b := newBench(t, goodPackage(t))
	b.leftovers()
	if oldLayout {
		current := filepath.Join(b.root(), "current")
		command := codexLinks(b.bin, current)[0].Path
		if err := errors.Join(os.Remove(command), b.link(oldTargets(current)[0], command)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.install(t.Context(), b.archive); err != nil {
		t.Fatal(err)
	}
	b.works()
	all := strings.Join(b.tree(), "\n")
	if strings.Contains(all, ".accts") || strings.Contains(all, "half") {
		t.Fatal("not tidy:\n" + all)
	}
	for p, want := range map[string]string{filepath.Join("releases", "1.0.0-here", "codex-package.json"): "old", "something-else": "stays"} {
		if raw, _ := os.ReadFile(filepath.Join(b.root(), p)); string(raw) != want {
			t.Fatalf("%s: %q", p, raw)
		}
	}
	if keepsHistory {
		if raw, _ := os.ReadFile(filepath.Join(b.root(), "selection-history")); !strings.HasPrefix(string(raw), "1.2.3-here\n1.0.0-here\n") {
			t.Fatalf("%q", raw)
		}
	}
}

// It was killed when all was done but for the tidying.
func TestCodexTidiesLater(t *testing.T) {
	b := newBench(t, goodPackage(t))
	b.leftovers()
	j := &journal{Mark: newMark()}
	if err := b.prepare(j); err != nil {
		t.Fatal(err)
	}
	if _, err := b.install(t.Context(), b.archive); err != nil {
		t.Fatal(err)
	}
	after := b.tree()
	for _, p := range j.Aside {
		if err := os.WriteFile(j.saved(p), []byte("old"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(j.Release, markFile), []byte(j.Mark), 0644); err != nil {
		t.Fatal(err)
	}
	j.Done = true
	if err := b.write(j); err != nil {
		t.Fatal(err)
	}
	b.placer().sweep()
	b.same(after, "later")
}

// Fails, is cancelled, and is killed before each change, on a new computer and on
// one with leftovers.
func TestCodexEveryStep(t *testing.T) {
	t.Run("new", func(t *testing.T) { everyStep(t, false) })
	t.Run("leftovers", func(t *testing.T) { everyStep(t, true) })
}

func everyStep(t *testing.T, leftovers bool) {
	steps := []string{"release", "link 1", "link 2", "marker", "path", "done"}
	if keepsHistory {
		steps = append(steps, "link 3", "history")
	}
	if leftovers {
		// The folder of the version, the marker, current, and the command.
		steps = append(steps, "aside 1", "aside 2", "aside 3", "aside 4")
		if keepsHistory {
			steps = append(steps, "aside 5", "aside 6")
		}
	}
	for _, how := range []string{"fails", "cancelled", "killed"} {
		for _, at := range steps {
			t.Run(how+" "+at, func(t *testing.T) {
				b := newBench(t, goodPackage(t))
				if leftovers {
					b.leftovers()
				}
				before := b.tree()
				reached, seen := false, map[string]int{}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				b.step = func(step string) error {
					seen[step]++
					if step != at && fmt.Sprint(step, " ", seen[step]) != at {
						return nil
					}
					reached = true
					switch {
					case how == "fails":
						return errHere
					case how == "cancelled":
						cancel()
						return nil
					}
					panic(errHere)
				}
				err := func() (err error) {
					// Nobody cleans up after a panic, like after a power cut.
					defer func() {
						if recover() != nil {
							err = errHere
						}
					}()
					_, err = b.install(ctx, b.archive)
					return err
				}()
				if how == "cancelled" && !errors.Is(err, context.Canceled) || how != "cancelled" && !errors.Is(err, errHere) {
					t.Fatal(err)
				}
				if !reached {
					t.Fatal("there is no such step")
				}
				next := b.placer()
				if how == "killed" {
					if !exists(next.journal()) {
						t.Fatal("nobody could know what was done")
					}
					next.sweep()
				}
				b.same(before, at)
				if _, err := next.install(t.Context(), b.archive); err != nil {
					t.Fatal("the next try:", err)
				}
				b.works()
			})
		}
	}
}

func TestCodexRefusesOthers(t *testing.T) {
	for name, c := range map[string]struct {
		data []byte
		set  func(*bench)
		want error
	}{
		"another sum":     {goodPackage(t), func(b *bench) { b.sum = strings.Repeat("0", 64) }, errBroken},
		"not an archive":  {[]byte("page"), nil, errBroken},
		"not signed":      {goodPackage(t), func(b *bench) { b.verify = func(context.Context, string, string) error { return errBroken } }, errBroken},
		"another version": {goodPackage(t), func(b *bench) { b.version = "1.2.4" }, errBroken},
		"says another":    {goodPackage(t), func(b *bench) { b.answer = func(context.Context, string) (string, error) { return "9", nil } }, errBroken},
		"does not run":    {goodPackage(t), func(b *bench) { b.answer = func(context.Context, string) (string, error) { return "", errHere } }, errHere},
		"cut off":         {goodPackage(t)[:150], nil, errBroken},
		"leads out":       {pack(t, entry{"../out", "x", 0}), nil, errBroken},
		"absolute":        {pack(t, entry{"/out", "x", 0}), nil, errBroken},
		"a link":          {pack(t, entry{"bin/codex", "/bin/sh", tar.TypeSymlink}), nil, errBroken},
		"twice the same":  {pack(t, entry{"bin/codex", "a", 0}, entry{"bin/codex", "b", 0}), nil, os.ErrExist},
		"empty":           {pack(t), nil, errBroken},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, c.data)
			if c.set != nil {
				c.set(b)
			}
			before := b.tree()
			if _, err := b.install(t.Context(), b.archive); !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			b.same(before, name)
		})
	}
}

// What does not come from OpenAI's installer stays as it is, and people are told
// about it before the download.
func TestCodexLeavesOthersAlone(t *testing.T) {
	root := filepath.Join(".codex", "packages", "standalone")
	mine := func(p string) error { return os.WriteFile(p, []byte("mine"), 0644) }
	elsewhere := func(p string) error { return linkFolderOrFile(filepath.Dir(filepath.Dir(p)), p) }
	for _, c := range []struct {
		path string
		put  func(string) error
	}{
		{filepath.Join(root, "current"), elsewhere},
		{filepath.Join(root, "current"), mine},
		{filepath.Join(root, "auto-update-version"), func(p string) error { return os.Mkdir(p, 0755) }},
		{filepath.Join(root, "releases", "1.2.3-here"), mine},
		{codexLinks(filepath.Join("apps", "bin"), "x")[0].Path, elsewhere},
	} {
		b, p := newBench(t, goodPackage(t)), c.path
		full := filepath.Join(b.home, p)
		if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0755), c.put(full)); err != nil {
			t.Fatal(err)
		}
		b.find = func() Found { return Found{State: Missing} }
		before := b.tree()
		_, err := b.install(t.Context(), b.archive)
		var way errInWay
		if !errors.Is(err, errTaken) || !errors.As(err, &way) || way.path != full {
			t.Fatal(p, err)
		}
		b.same(before, p)
		if err := b.ready(t.Context()); !errors.As(err, &way) {
			t.Fatal(p, "not known before the download:", err)
		}
		var s State
		if (&Job{name: codexName}).explain(&s, err); s.Title != "Codex CLI 没有装好" || s.Text != "请先移走 "+full {
			t.Fatalf("%+v", s)
		}
	}
}

// channel serves what OpenAI's address for the newest version says.
func channel(t *testing.T, reply http.HandlerFunc) *codexPlacer {
	s := httptest.NewServer(reply)
	t.Cleanup(s.Close)
	return &codexPlacer{client: s.Client(), channel: s.URL, files: codexFiles{target: "aarch64-apple-darwin"}}
}

func TestCodexResolve(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	good := `{"tag_name":"rust-v0.180.0","assets":[{"name":"codex-package-x86_64-apple-darwin.tar.gz","digest":"sha256:00"},` +
		`{"name":"codex-package-aarch64-apple-darwin.tar.gz","digest":"sha256:` + sum + `","browser_download_url":"https://example.invalid/elsewhere"}]}`
	say := func(status int, text string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, text)
		}
	}
	c := channel(t, say(200, good))
	address, err := c.resolve(t.Context())
	// Built here, wherever the answer points.
	if err != nil || address != "https://releases.openai.com/codex/releases/0.180.0/codex-package-aarch64-apple-darwin.tar.gz" || c.sum != sum || c.version != "0.180.0" {
		t.Fatal(address, c.sum, err)
	}
	for name, x := range map[string]struct {
		reply http.HandlerFunc
		want  error
	}{
		"busy":            {say(503, ""), errOffline},
		"gone":            {say(404, ""), errRefused},
		"cut off":         {say(200, good[:80]), errOffline},
		"odd version":     {say(200, strings.Replace(good, "0.180.0", "../../x", 1)), errRefused},
		"test version":    {say(200, strings.Replace(good, "0.180.0", "0.181.0-alpha.1", 1)), errRefused},
		"no sum":          {say(200, strings.Replace(good, "sha256:"+sum, "", 1)), errRefused},
		"short sum":       {say(200, strings.Replace(good, sum, "abcd", 1)), errRefused},
		"another machine": {say(200, strings.Replace(good, "package-aarch64", "package-other", 1)), errRefused},
		"sign-in page": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>")
		}, errOffline},
	} {
		c := channel(t, x.reply)
		if _, err := c.resolve(t.Context()); !errors.Is(err, x.want) || c.sum != "" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The whole way: asking for the version, a broken connection, a new start of this
// program, and an existing Codex.
func TestCodexJob(t *testing.T) {
	data := goodPackage(t)
	b := newBench(t, data)
	if err := os.Remove(b.archive); err != nil {
		t.Fatal(err)
	}
	o := newOrigin(t, 1)
	o.data = data
	o.breaks = []int{100, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	sum := sha256.Sum256(data)
	asked := 0
	job := func() *Job {
		c := b.placer()
		c.sum, c.version = "", ""
		d := o.download(c.dir)
		d.name, d.url = "codex.tar.gz", ""
		d.resolve = func(context.Context) error {
			if asked++; asked == 1 {
				return errOffline
			}
			d.url, c.sum, c.version = o.URL+"/1.2.3/codex.tar.gz", hex.EncodeToString(sum[:]), "1.2.3"
			return nil
		}
		return &Job{name: codexName, system: "darwin", direct: true, page: codexPage, general: codexPage, other: "打开官方说明", image: d, place: c.install, sweep: c.sweep, find: c.find,
			ready: func(context.Context) error {
				if c.find().State != Missing {
					return errTaken
				}
				return nil
			}, another: func() bool { return false }, fits: func() bool { return true }, Running: func() bool { return false }, now: time.Now, firstRun: time.Second,
			Open: func(a string) error { t.Error("opens", a); return nil }}
	}
	wait := func(j *Job, phase string) State {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			if s := j.State(); s.Phase == phase && !j.busy() {
				return s
			}
			if time.Now().After(end) {
				t.Fatalf("%+v, not %q", j.State(), phase)
			}
		}
	}
	j := job()
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	if s := wait(j, Failed); s.Title != "下载断了" || s.Retry != "继续下载" || s.Other != "打开官方说明" {
		t.Fatalf("%+v", s)
	}
	j.Close()
	o.breaks, o.ranges = nil, nil
	j = job()
	j.Prepare()
	if s := j.State(); s.Phase != Failed || s.Retry != "继续下载" || len(o.ranges) > 0 {
		t.Fatalf("%+v", s)
	}
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	if s := wait(j, Done); s.Title != "Codex CLI 已装好" {
		t.Fatalf("%+v", s)
	}
	b.works()
	if o.ranges[0] != "bytes=100-" || exists(j.image.image()) {
		t.Fatal(o.ranges)
	}
	// One that turns up only now is taken as it is.
	n := len(o.ranges)
	j = job()
	j.find = func() Found { return Found{State: Missing} }
	b.taken = true
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	if s := wait(j, Failed); len(o.ranges) != n {
		t.Fatalf("downloaded all the same: %+v", s)
	}
	j.find = b.find
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	wait(j, Done)
}

func TestFindCodex(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	name := "codex"
	if filepath.Separator == '\\' {
		name = "codex.cmd" // npm
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, nil, 0755); err != nil {
		t.Fatal(err)
	}
	if f := FindCodex(); f != (Found{State: Installed, Name: "Codex CLI", Path: p}) {
		t.Fatalf("%+v", f)
	}
	alias := "alias codex=other"
	inShell.Store(&alias)
	defer inShell.Store(nil)
	if f := FindCodex(); f.State != Unknown {
		t.Fatalf("%+v", f)
	}
}

func TestNewFolders(t *testing.T) {
	dir := t.TempDir()
	got := newFolders([]string{filepath.Join(dir, "a", "b", "c"), filepath.Join(dir, "a", "d", "e"), filepath.Join(dir, "f")})
	if want := []string{filepath.Join(dir, "a"), filepath.Join(dir, "a", "b"), filepath.Join(dir, "a", "d")}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
}
