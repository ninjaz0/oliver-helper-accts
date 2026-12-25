package appinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// testKey stands in for the environment of the user.
func testKey(name string) string {
	return `Software\accts-test-` + fmt.Sprint(os.Getpid()) + "-" + filepath.Base(filepath.Dir(name)) + "-" + filepath.Base(name)
}

func benchPlan(home, bin string) (*pathEdit, error) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, testKey(home), registry.ALL_ACCESS)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	if _, _, err := k.GetStringValue("Path"); err != nil {
		if err := k.SetExpandStringValue("Path", `%USERPROFILE%\mine`); err != nil {
			return nil, err
		}
	}
	return planPathIn(testKey(home), bin)
}

func benchPath(home string) string {
	k, err := registry.OpenKey(registry.CURRENT_USER, testKey(home), registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, _ := k.GetStringValue("Path")
	return v
}

func TestMain(m *testing.M) {
	code := m.Run()
	if k, err := registry.OpenKey(registry.CURRENT_USER, "Software", registry.ENUMERATE_SUB_KEYS); err == nil {
		names, _ := k.ReadSubKeyNames(-1)
		k.Close()
		for _, n := range names {
			if strings.HasPrefix(n, "accts-test-"+fmt.Sprint(os.Getpid())+"-") {
				_ = registry.DeleteKey(registry.CURRENT_USER, `Software\`+n)
			}
		}
	}
	os.Exit(code)
}

func TestUserPath(t *testing.T) {
	const bin = `C:\Users\Lin 小林\AppData\Local\Programs\OpenAI\Codex\bin`
	key := testKey(t.TempDir())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	value := func() (string, uint32) {
		v, kind, err := k.GetStringValue("Path")
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Fatal(err)
		}
		return v, kind
	}
	for _, old := range []string{"", `%USERPROFILE%\AppData\Local\Microsoft\WindowsApps`, `C:\a;;C:\b;`, `"C:\with quotes";D:\`} {
		for _, kind := range []uint32{registry.SZ, registry.EXPAND_SZ} {
			set := k.SetStringValue
			if kind == registry.EXPAND_SZ {
				set = k.SetExpandStringValue
			}
			if err := set("Path", old); err != nil {
				t.Fatal(err)
			}
			e, err := planPathIn(key, bin)
			if err != nil || e.New {
				t.Fatal(e, err)
			}
			if err := e.apply(); err != nil {
				t.Fatal(err)
			}
			if v, now := value(); !strings.HasPrefix(v, old) || !strings.HasSuffix(v, bin) || now != kind {
				t.Fatalf("%q became %q (%d)", old, v, now)
			}
			applied, _ := value()
			if err := e.undo(); err != nil {
				t.Fatal(err)
			}
			if v, now := value(); v != old || now != kind {
				t.Fatalf("%q came back as %q (%d)", old, v, now)
			}
			// Another program has added something behind it.
			if err := set("Path", applied+`;E:\more`); err != nil {
				t.Fatal(err)
			}
			if err := e.undo(); err != nil {
				t.Fatal(err)
			}
			if v, _ := value(); strings.Contains(v, "OpenAI") || v != old+`;E:\more` && v != old+`E:\more` {
				t.Fatalf("%q", v)
			}
		}
	}
	if err := k.DeleteValue("Path"); err != nil {
		t.Fatal(err)
	}
	e, err := planPathIn(key, bin)
	if err != nil || !e.New {
		t.Fatal(e, err)
	}
	if err := errors.Join(e.apply(), e.undo()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := k.GetStringValue("Path"); !errors.Is(err, registry.ErrNotExist) {
		t.Fatal("a PATH stays that was not there", err)
	}
}

func TestJunction(t *testing.T) {
	dir := t.TempDir()
	target, path := filepath.Join(dir, "目标 folder"), filepath.Join(dir, "link")
	if err := errors.Join(os.Mkdir(target, 0755), os.WriteFile(filepath.Join(target, "file"), []byte("x"), 0644)); err != nil {
		t.Fatal(err)
	}
	if err := linkFolderOrFile(target, path); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(path, "file")); err != nil || string(raw) != "x" {
		t.Fatal(err)
	}
	if to, err := os.Readlink(path); err != nil || !sameTarget(to, target) {
		t.Fatal(to, err)
	}
	if err := linkFolderOrFile(target, path); err == nil {
		t.Fatal("replaced something")
	}
	if err := os.Remove(path); err != nil || !exists(filepath.Join(target, "file")) {
		t.Fatal("the target went as well", err)
	}
}

func TestSignedByOpenAI(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{self, filepath.Join(os.Getenv("SystemRoot"), "System32", "kernel32.dll"), filepath.Join(t.TempDir(), "none.exe")} {
		if err := officialProgram(t.Context(), p, "bin/codex.exe"); !errors.Is(err, errBroken) || SignedByOpenAI(p) {
			t.Error(p, err)
		}
	}
	// The two exceptions of a release, and nothing beyond them.
	changed := filepath.Join(t.TempDir(), "changed.dll")
	raw, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "vcruntime140.dll"))
	if err != nil {
		t.Log("no library that Microsoft has signed here:", err)
		return
	}
	microsoft := filepath.Join(t.TempDir(), "vcruntime140.dll")
	raw2 := append([]byte{}, raw...)
	raw2[len(raw2)/2] ^= 1
	if err := errors.Join(os.WriteFile(microsoft, raw, 0644), os.WriteFile(changed, raw2, 0644)); err != nil {
		t.Fatal(err)
	}
	const rg, runtime = "codex-path/rg.exe", "codex-resources/voice/bin/vcruntime140.dll"
	for _, c := range []struct {
		program, name string
		ok            bool
	}{
		{self, rg, true}, // the test itself has no signature
		{self, runtime, false},
		{self, "codex-resources/rg.exe", false},
		{microsoft, runtime, true},
		{microsoft, rg, false},
		{microsoft, "bin/codex.exe", false},
		{changed, runtime, false},
		{changed, rg, false},
	} {
		if err := officialProgram(t.Context(), c.program, c.name); (err == nil) != c.ok {
			t.Errorf("%s as %s: %v", filepath.Base(c.program), c.name, err)
		}
	}
}

// The client keeps running while somebody deletes Codex and its folder from PATH.
func TestPathOfThisProgramIsOld(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bin")
	t.Setenv("PATH", os.Getenv("PATH")+";"+bin)
	home := filepath.Join(t.TempDir(), "home")
	if e, err := benchPlan(home, bin); err != nil || e == nil {
		t.Fatal("a new terminal would not find it", e, err)
	}
}

// hinder makes a folder that cannot be moved or removed, like one whose program
// is running.
func hinder(t *testing.T, dir string) (free func()) {
	t.Helper()
	var file string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			file = p
		}
		return err
	})
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	open := true
	free = func() {
		if open {
			open = false
			windows.CloseHandle(h)
		}
	}
	t.Cleanup(free)
	return free
}
