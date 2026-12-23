package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// The new program of these tests is this test binary with a different end. As a
// new program it only has to say what it is.
func init() {
	Build = "700" // Simulate a packaged client in tests against the real gateway.
	if len(os.Args) == 2 && os.Args[1] == SelfCheckArg {
		exe, _ := os.Executable()
		raw, _ := os.ReadFile(exe)
		_, tail, _ := bytes.Cut(raw[max(0, len(raw)-200):], []byte("\nTEST-BUILD "))
		Build = string(tail)
		AnswerSelfCheck(os.Args)
		os.Exit(0)
	}
}

type releaseServer struct {
	*httptest.Server
	mu       sync.Mutex
	files    map[string][]byte
	signed   map[int][]byte
	cutAfter int // bytes of an answer before the connection breaks, 0 for never
	requests []string
	status   int
	noRange  bool
}

type updateSetup struct {
	srv      *releaseServer
	src      *UpdateSource
	app      string
	old, new []byte
	release  update.Release
	key      ed25519.PrivateKey
}

func newUpdateSetup(t *testing.T) *updateSetup {
	t.Helper()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	u := &updateSetup{srv: &releaseServer{files: map[string][]byte{}, signed: map[int][]byte{}}}
	u.old = append(bytes.Clone(self), "\nTEST-BUILD 700"...)
	u.new = append(bytes.Clone(self), "\nTEST-BUILD 710"...)
	u.srv.Server = httptest.NewTLSServer(http.HandlerFunc(u.srv.serve))
	t.Cleanup(u.srv.Close)
	u.app = filepath.Join(t.TempDir(), "带 空格", "OliverACCTS.exe")
	if err := os.MkdirAll(filepath.Dir(u.app), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u.app, u.old, 0o755); err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(nil)
	u.key = priv
	u.src, err = newUpdateSource(t.TempDir(), u.srv.URL, "", false, []update.ReleaseKey{{Name: "main", Public: pub}})
	if err != nil {
		t.Fatal(err)
	}
	u.src.client = u.srv.Client()
	u.src.GOOS, u.src.GOARCH = "windows", "amd64" // one file, on every system

	patch, err := update.CreateDelta(u.old, u.new)
	if err != nil {
		t.Fatal(err)
	}
	f := u.srv.put(u.new)
	f.Path = update.WindowsProgram
	name := "0.7.0-0.7.1-" + sha256Hex(patch)[:12] + ".oad"
	u.srv.files["/downloads/deltas/"+name] = patch
	u.release = update.Release{Product: update.Product, Version: "0.7.1", Build: 710, PublishedAt: "2026-12-24T00:00:00Z", Windows: map[string]*update.BundleRelease{"amd64": {
		Files: []update.FileArtifact{f},
		Deltas: []update.DeltaArtifact{{FromVersion: "0.7.0", Path: update.WindowsProgram, SourceSHA256: sha256Hex(u.old), TargetSHA256: f.SHA256,
			PatchURL: "/downloads/deltas/" + name, PatchSHA256: sha256Hex(patch), PatchSize: int64(len(patch))}},
	}}}
	u.publish(t)
	return u
}

func (s *releaseServer) put(data []byte) update.FileArtifact {
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestSpeed)
	_, _ = zw.Write(data)
	_ = zw.Close()
	sum := sha256Hex(gz.Bytes())
	s.files["/downloads/files/"+sum+".gz"] = gz.Bytes()
	return update.FileArtifact{SHA256: sha256Hex(data), Size: int64(len(data)), Mode: 0o755, GzURL: "/downloads/files/" + sum + ".gz", GzSHA256: sum, GzSize: int64(gz.Len())}
}

func (u *updateSetup) publish(t *testing.T) {
	t.Helper()
	payload, _ := json.Marshal(u.release)
	signed, err := update.SignRelease(payload, u.key)
	if err != nil {
		t.Fatal(err)
	}
	u.srv.signed[u.release.Build] = signed
}

func (s *releaseServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, strings.TrimSpace(r.URL.Path+" "+r.Header.Get("Range")))
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if r.URL.Path == "/api/releases/policy" {
		fmt.Fprint(w, `{"build":710,"required":true,"spread":600}`)
		return
	}
	if n, ok := strings.CutPrefix(r.URL.Path, "/api/releases/signed/"); ok {
		build, _ := strconv.Atoi(n)
		if s.signed[build] == nil {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write(s.signed[build])
		return
	}
	if s.noRange {
		r.Header.Del("Range")
	}
	data, ok := s.files[r.URL.Path]
	if !ok {
		w.WriteHeader(404)
		return
	}
	var out http.ResponseWriter = w
	if s.cutAfter > 0 {
		out = &cutWriter{w, s.cutAfter}
	}
	http.ServeContent(out, r, "", time.Time{}, bytes.NewReader(data))
}

type cutWriter struct {
	http.ResponseWriter
	left int
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if len(p) > c.left {
		_, _ = c.ResponseWriter.Write(p[:c.left])
		c.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	c.left -= len(p)
	return c.ResponseWriter.Write(p)
}

func (u *updateSetup) stage(t *testing.T) (string, error) {
	t.Helper()
	r, err := u.src.Release(t.Context(), u.release.Build)
	if err != nil {
		return "", err
	}
	return u.src.Stage(t.Context(), u.app, r, nil)
}

func (u *updateSetup) check(t *testing.T, stage string) {
	t.Helper()
	got, err := os.ReadFile(stage)
	if err != nil || !bytes.Equal(got, u.new) {
		t.Fatal("wrong program", err)
	}
	if now, _ := os.ReadFile(u.app); !bytes.Equal(now, u.old) {
		t.Fatal("the installed program has changed")
	}
	if entries, _ := os.ReadDir(filepath.Dir(u.app)); len(entries) != 2 {
		t.Fatal("left something behind", entries)
	}
	if _, err := os.Stat(u.src.cacheDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the cache is still there")
	}
}

func TestStageUpdate(t *testing.T) {
	u := newUpdateSetup(t)
	if p, err := u.src.Policy(t.Context()); err != nil || p != (UpdatePolicy{Build: 710, Required: true, Spread: 600}) {
		t.Fatal(p, err)
	}
	r, err := u.src.Release(t.Context(), 710)
	if err != nil {
		t.Fatal(err)
	}
	var seen []UpdateProgress
	stage, err := u.src.Stage(t.Context(), u.app, r, func(p UpdateProgress) { seen = append(seen, p) })
	if err != nil {
		t.Fatal(err)
	}
	u.check(t, stage)
	if last := seen[len(seen)-1]; last.Stage != StageVerifying || seen[len(seen)-2].Done != seen[len(seen)-2].Total {
		t.Fatalf("%+v", seen)
	}
	if !slices.ContainsFunc(u.srv.requests, func(r string) bool { return strings.Contains(r, "/deltas/") }) ||
		slices.ContainsFunc(u.srv.requests, func(r string) bool { return strings.Contains(r, "/files/") }) {
		t.Fatal("did not use the patch", u.srv.requests)
	}
	// Already there: nothing is downloaded again.
	n := len(u.srv.requests)
	if again, err := u.src.Stage(t.Context(), u.app, r, nil); err != nil || again != stage || len(u.srv.requests) != n {
		t.Fatal(again, err)
	}
	// One changed byte and it starts over.
	raw, _ := os.ReadFile(stage)
	raw[1000] ^= 1
	_ = os.WriteFile(stage, raw, 0o755)
	if _, err := u.src.Stage(t.Context(), u.app, r, nil); err != nil {
		t.Fatal(err)
	}
	u.check(t, stage)
	RemoveOldStages(u.app)
	if entries, _ := os.ReadDir(filepath.Dir(u.app)); len(entries) != 1 {
		t.Fatal(entries)
	}
}

func TestStageFallsBackToWholeFiles(t *testing.T) {
	for name, change := range map[string]func(*updateSetup){
		"another program is installed": func(u *updateSetup) { u.old = append(u.old, 'x'); _ = os.WriteFile(u.app, u.old, 0o755) },
		"the patch gives something else": func(u *updateSetup) {
			other, _ := update.CreateDelta(u.old, append(bytes.Clone(u.new), 'x'))
			d := &u.release.Windows["amd64"].Deltas[0]
			u.srv.files[d.PatchURL] = other
			d.PatchSHA256, d.PatchSize = sha256Hex(other), int64(len(other))
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdateSetup(t)
			change(u)
			u.publish(t)
			stage, err := u.stage(t)
			if err != nil {
				t.Fatal(err)
			}
			u.check(t, stage)
		})
	}
}

// A bad connection does not start over each time.
func TestDownloadContinues(t *testing.T) {
	u := newUpdateSetup(t)
	u.release.Windows["amd64"].Deltas = nil
	u.publish(t)
	size := int(u.release.Windows["amd64"].Files[0].GzSize)
	u.srv.cutAfter = size/3 + 1
	stage, err := u.stage(t)
	if err != nil {
		t.Fatal(err)
	}
	u.check(t, stage)
	if last := u.srv.requests[len(u.srv.requests)-1]; !strings.Contains(last, "bytes=") || strings.Contains(last, "bytes=0-") {
		t.Fatal("started over", u.srv.requests)
	}

	// Also after the program was closed in between.
	u = newUpdateSetup(t)
	u.release.Windows["amd64"].Deltas = nil
	u.publish(t)
	f := u.release.Windows["amd64"].Files[0]
	_ = os.MkdirAll(u.src.cacheDir(), 0o700)
	_ = os.WriteFile(filepath.Join(u.src.cacheDir(), f.GzSHA256+".part"), u.srv.files[f.GzURL][:1000], 0o600)
	if stage, err = u.stage(t); err != nil {
		t.Fatal(err)
	}
	u.check(t, stage)
	if last := u.srv.requests[len(u.srv.requests)-1]; !strings.HasSuffix(last, "bytes=1000-") {
		t.Fatal(last)
	}
}

// A proxy that forgets the range and breaks off at the same place every time.
func TestDownloadThatStandsStillEnds(t *testing.T) {
	u := newUpdateSetup(t)
	u.release.Windows["amd64"].Deltas = nil
	u.publish(t)
	u.srv.noRange, u.srv.cutAfter = true, int(u.release.Windows["amd64"].Files[0].GzSize)/2
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	_, err := u.src.Stage(ctx, u.app, &u.release, nil)
	if err == nil || ctx.Err() != nil {
		t.Fatal("never ends", err)
	}
	if n := len(u.srv.requests); n > 2*updateTries {
		t.Fatal(n, "requests")
	}
	if errors.As(err, new(UpdateHereError)) {
		t.Fatal("blames this computer", err)
	}
}

// The installer asks this in a process of its own, with nothing but the folder.
func TestStillWanted(t *testing.T) {
	answer := `{"build":710,"required":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answer == "" {
			w.WriteHeader(502)
			return
		}
		fmt.Fprint(w, answer)
	}))
	defer srv.Close()
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{"serverUrl": srv.URL, "insecureLocal": true})
	if err := os.WriteFile(filepath.Join(dir, "ui-config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		answer string
		build  int
		yes    bool
		err    bool
	}{{answer, 710, true, false}, {answer, 709, false, false}, {`{"build":0}`, 710, false, false}, {"", 710, false, true}, {"{", 710, false, true},
		{"null", 710, false, true}, {"{}", 710, false, true}, {`{"build":null}`, 710, false, true}} {
		answer = c.answer
		if yes, err := StillWanted(t.Context(), dir, c.build); yes != c.yes || (err != nil) != c.err {
			t.Errorf("%q: %v %v", c.answer, yes, err)
		}
	}
}

// Settings that this version cannot read are no reason not to ask for the next.
func TestUpdateSourceWithoutSettings(t *testing.T) {
	for name, raw := range map[string]string{"none": "", "broken": "{", "from the future": `{"serverUrl":["https://example.test"]}`, "no address": `{"deviceName":"x"}`} {
		dir := t.TempDir()
		if raw != "" {
			if err := os.WriteFile(filepath.Join(dir, "ui-config.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "device-token"), []byte("token"), 0o600); err != nil {
			t.Fatal(err)
		}
		src, err := NewUpdateSource(dir)
		if err != nil || src.base.String() != defaultServerURLFromEnv() {
			t.Fatal(name, err)
		}
		if raw != "" && src.device != nil {
			t.Fatal(name, "sends the login to a server that nobody has confirmed")
		}
		src.Close()
	}
}

// Only what certainly lies on this computer may lock it out in the end.
func TestWhoIsToBlame(t *testing.T) {
	here := func(change func(*updateSetup)) bool {
		u := newUpdateSetup(t)
		change(u)
		r, err := u.src.Release(t.Context(), 710)
		if err == nil {
			_, err = u.src.Stage(t.Context(), u.app, r, nil)
		}
		if err == nil {
			t.Fatal("no error")
		}
		return errors.As(err, new(UpdateHereError))
	}
	for name, change := range map[string]func(*updateSetup){
		"signature": func(u *updateSetup) { _, u.key, _ = ed25519.GenerateKey(nil); u.publish(t) },
		"number": func(u *updateSetup) {
			u.srv.signed[710] = u.srv.signed[711]
			u.release.Build = 711
			u.publish(t)
			u.srv.signed[710] = u.srv.signed[711]
		},
		"file": func(u *updateSetup) {
			u.release.Windows["amd64"].Deltas = nil
			u.publish(t)
			p := u.release.Windows["amd64"].Files[0].GzURL
			u.srv.files[p] = bytes.Repeat([]byte("x"), len(u.srv.files[p]))
		},
		"server": func(u *updateSetup) { u.srv.status = 503 },
	} {
		if here(change) {
			t.Error("blames this computer:", name)
		}
	}
	if !here(func(u *updateSetup) { _ = os.Remove(u.app) }) || !here(func(u *updateSetup) { _ = os.WriteFile(u.src.cacheDir(), nil, 0o600) }) {
		t.Error("does not blame this computer")
	}
}

func TestUpdateRefused(t *testing.T) {
	nothing := func(t *testing.T, u *updateSetup) {
		t.Helper()
		if entries, _ := os.ReadDir(filepath.Dir(u.app)); len(entries) != 1 {
			t.Fatal("left something next to the program", entries)
		}
	}
	t.Run("signed by somebody else", func(t *testing.T) {
		u := newUpdateSetup(t)
		_, u.key, _ = ed25519.GenerateKey(nil)
		u.publish(t)
		if _, err := u.stage(t); !errors.Is(err, update.ErrUntrustedRelease) {
			t.Fatal(err)
		}
		nothing(t, u)
	})
	t.Run("no keys built in", func(t *testing.T) {
		u := newUpdateSetup(t)
		u.src.keys = nil
		if _, err := u.stage(t); err == nil || len(u.srv.requests) != 0 {
			t.Fatal(err)
		}
	})
	t.Run("another release under this number", func(t *testing.T) {
		u := newUpdateSetup(t)
		u.srv.signed[720] = u.srv.signed[710]
		if _, err := u.src.Release(t.Context(), 720); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("older, or too far ahead", func(t *testing.T) {
		u := newUpdateSetup(t)
		u.release.MinBuild = 705
		for build, ok := range map[int]bool{700: false, 705: true, 709: true, 710: false, 720: false} {
			if err := u.src.AppliesTo(&u.release, build); (err == nil) != ok {
				t.Error(build, err)
			}
		}
	})
	t.Run("files changed on the server", func(t *testing.T) {
		u := newUpdateSetup(t)
		for p, data := range u.srv.files {
			data = bytes.Clone(data)
			data[len(data)/2] ^= 1
			u.srv.files[p] = data
		}
		if _, err := u.stage(t); err == nil || !strings.Contains(err.Error(), "校验") {
			t.Fatal(err)
		}
		nothing(t, u)
	})
	t.Run("does not run here", func(t *testing.T) {
		u := newUpdateSetup(t)
		f := u.srv.put([]byte("not a program"))
		f.Path = update.WindowsProgram
		u.release.Windows["amd64"] = &update.BundleRelease{Files: []update.FileArtifact{f}}
		u.publish(t)
		if _, err := u.stage(t); err == nil || !strings.Contains(err.Error(), "无法在这台电脑上运行") {
			t.Fatal(err)
		}
		nothing(t, u)
	})
	t.Run("says it is another build", func(t *testing.T) {
		u := newUpdateSetup(t)
		u.release.Build = 711
		u.publish(t)
		if _, err := u.stage(t); err == nil || !strings.Contains(err.Error(), "身份不符") {
			t.Fatal(err)
		}
		nothing(t, u)
	})
	t.Run("server down", func(t *testing.T) {
		u := newUpdateSetup(t)
		r, err := u.src.Release(t.Context(), 710)
		if err != nil {
			t.Fatal(err)
		}
		u.srv.status = 503
		if _, err := u.src.Release(t.Context(), 710); !errors.Is(err, ErrUpdateServer) {
			t.Fatal(err)
		}
		if _, err := u.src.Stage(t.Context(), u.app, r, nil); !errors.Is(err, ErrUpdateServer) {
			t.Fatal(err)
		}
		nothing(t, u)
	})
	t.Run("cancelled", func(t *testing.T) {
		u := newUpdateSetup(t)
		r, err := u.src.Release(t.Context(), 710)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := u.src.Stage(ctx, u.app, r, nil); err == nil {
			t.Fatal("went on")
		}
		nothing(t, u)
	})
	t.Run("another origin", func(t *testing.T) {
		u := newUpdateSetup(t)
		for _, ref := range []string{"https://example.com/x", "//example.com/x", "http://" + strings.TrimPrefix(u.srv.URL, "https://") + "/x"} {
			if _, err := u.src.resolve(ref); err == nil {
				t.Error(ref)
			}
		}
	})
}

func TestInstallBlock(t *testing.T) {
	dir := t.TempDir()
	exe, app := filepath.Join(dir, "A.exe"), filepath.Join(dir, "A.app")
	_ = os.WriteFile(exe, nil, 0o755)
	_ = os.Mkdir(app, 0o755)
	if r := InstallBlock(exe, "windows"); r != "" {
		t.Fatal(r)
	}
	if r := InstallBlock(app, "darwin"); r != "" {
		t.Fatal(r)
	}
	for _, c := range [][2]string{{"", "windows"}, {"A.exe", "windows"}, {app, "windows"}, {exe, "darwin"}, {"/Volumes/X/A.app", "darwin"}, {"/private/AppTranslocation/1/d/A.app", "darwin"}, {filepath.Join(dir, "missing.exe"), "windows"}} {
		if InstallBlock(c[0], c[1]) == "" {
			t.Error("accepted", c)
		}
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 {
		_ = os.Chmod(dir, 0o555)
		defer os.Chmod(dir, 0o755)
		if r := InstallBlock(exe, "windows"); !strings.Contains(r, "权限") {
			t.Fatal(r)
		}
	}
}

func TestSelfCheckLooksAtNothing(t *testing.T) {
	u := newUpdateSetup(t)
	home := t.TempDir()
	cmd := exec.Command(u.app, SelfCheckArg)
	cmd.Env = append(os.Environ(), "HOME="+home, "APPDATA="+home, "XDG_CONFIG_HOME="+home)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != `{"product":"oliver-accts","build":"700"}` {
		t.Fatalf("%s %v", out, err)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatal(entries)
	}
}

// While an update runs, only the program that will stay may write.
func TestWhoMayWriteDuringAnUpdate(t *testing.T) {
	old := Build
	defer func() { Build = old }()
	for phase, may := range map[string][2]bool{UpdatePrepared: {false, false}, UpdateReady: {false, true}, UpdateTrial: {true, true}, UpdateUndo: {true, false}} {
		dir := t.TempDir()
		if err := testRecord(filepath.Join(dir, "test.app"), phase).Save(dir); err != nil {
			t.Fatal(err)
		}
		for i, build := range []string{"700", "701"} {
			Build = build
			if err := checkUpdateJournal(dir); (err == nil) != may[i] {
				t.Error(phase, build, err)
			}
		}
	}
}

func TestFingerprint(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "A.app")
	files := map[string]string{"Contents/MacOS/a": "a", "Contents/b": "b"}
	b := &update.BundleRelease{}
	for p, text := range map[string]string{"Contents/b": "b", "Contents/MacOS/a": "a"} {
		b.Files = append(b.Files, update.FileArtifact{Path: p, SHA256: sha256Hex([]byte(text)), Size: 1, Mode: 0o644})
	}
	put := func(p, text string) {
		p = filepath.Join(app, filepath.FromSlash(p))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	for p, text := range files {
		put(p, text)
	}
	is := func() string {
		t.Helper()
		f, err := Fingerprint(app)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	signed := ReleaseFingerprint("darwin", b)
	if runtime.GOOS != "windows" && is() != signed {
		t.Fatal("not what was signed")
	}
	before := is()
	put("Contents/b", "c")
	if is() == before {
		t.Fatal("a changed file")
	}
	put("Contents/b", "b")
	put("Contents/c", "")
	if is() == before {
		t.Fatal("one more file")
	}
	_ = os.Remove(filepath.Join(app, "Contents", "c"))
	if is() != before {
		t.Fatal("not stable")
	}
	if one, err := Fingerprint(filepath.Join(app, "Contents", "b")); err != nil || one != ReleaseFingerprint("windows", &update.BundleRelease{Files: []update.FileArtifact{{SHA256: sha256Hex([]byte("b"))}}}) {
		t.Fatal(one, err)
	}
	if _, err := Fingerprint(filepath.Join(root, "nothing")); err == nil {
		t.Fatal("no error")
	}
}

func TestInstallerURL(t *testing.T) {
	artifact := func(name string) *update.WindowsArtifact {
		return &update.WindowsArtifact{Filename: name, URL: "/downloads/" + name, SHA256: sha256Hex([]byte(name)), Size: 1}
	}
	for _, tc := range []struct {
		os, arch, want string
		alias          bool
	}{
		{"darwin", "arm64", "client.dmg", false},
		{"windows", "arm64", "arm64.exe", false},
		{"windows", "amd64", "amd64.exe", false},
		{"windows", "386", "", false},
		{"darwin", "amd64", "", true},
	} {
		t.Run(tc.os+"-"+tc.arch, func(t *testing.T) {
			dmg := update.DMGArtifact(*artifact("client.dmg"))
			if tc.alias {
				dmg.URL = "/downloads/latest.dmg"
			}
			m := update.ReleaseManifest{Version: "0.7.0", Build: 700, DMG: &dmg, Windows: &update.WindowsRelease{AMD64: artifact("amd64.exe"), ARM64: artifact("arm64.exe")}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/releases/latest" {
					t.Error(r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(m)
			}))
			defer srv.Close()
			src, err := newUpdateSource(t.TempDir(), srv.URL, "", true, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			src.GOOS, src.GOARCH = tc.os, tc.arch
			got, err := src.InstallerURL(t.Context())
			if tc.want == "" {
				if !errors.Is(err, update.ErrInvalidManifest) || got != "" {
					t.Fatal(got, err)
				}
			} else if err != nil || got != srv.URL+"/downloads/"+tc.want {
				t.Fatal(got, err)
			}
		})
	}
}

// The installer writes while the new program reads, in another process. A record
// that is gone for a moment would tell that program to leave.
func TestUpdateRecordIsNeverGone(t *testing.T) {
	dir := t.TempDir()
	r := testRecord(filepath.Join(dir, "test.app"), UpdateReady)
	if err := r.Save(dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan int)
	go func() {
		n := 0
		for ; ctx.Err() == nil; n++ {
			r.Starts = n
			if err := r.Save(dir); err != nil {
				t.Error("write", n, err)
				break
			}
		}
		done <- n
	}()
	reads := 0
	for ; ctx.Err() == nil; reads++ {
		if now, err := ReadUpdateRecord(dir); err != nil || now == nil {
			t.Error("read", reads, now, err)
			break
		}
	}
	cancel()
	if writes := <-done; writes < 20 || reads < 20 {
		t.Fatal("too few to prove anything", writes, reads)
	}
}
