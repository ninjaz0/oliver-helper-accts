package appinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const plist = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
	<key>CFBundleDisplayName</key><string>ChatGPT</string>
	<key>CFBundleIdentifier</key>
	<string>%ID%</string>
	<key>CFBundleShortVersionString</key><string>26.1218.51550</string>
	<key>Nested</key><dict><key>CFBundleIdentifier</key><string>com.example.nested</string></dict>
</dict></plist>`

func makeApp(t *testing.T, app, id string) string {
	t.Helper()
	contents := filepath.Join(app, "Contents")
	if err := os.MkdirAll(filepath.Join(contents, "MacOS"), 0755); err != nil {
		t.Fatal(err)
	}
	text := []byte(strings.Replace(plist, "%ID%", id, 1))
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), text, 0644); err != nil {
		t.Fatal(err)
	}
	return app
}

func anywhere(string) bool { return true }

func TestFindBundle(t *testing.T) {
	dir := t.TempDir()
	usual := filepath.Join(dir, "Applications", "ChatGPT.app")
	old := filepath.Join(dir, "Applications", "Codex.app")
	other := filepath.Join(dir, "Desktop", "ChatGPT.app")
	places := []string{usual, old}

	if f := findBundle(places, nil, anywhere); f != (Found{State: Missing}) {
		t.Fatal("found one in empty folders", f)
	}
	// ChatGPT Classic has the same name but is another application.
	makeApp(t, usual, "com.openai.chat")
	if f := findBundle(places, nil, anywhere); f.State != Missing {
		t.Fatal("took ChatGPT Classic for ChatGPT", f)
	}
	makeApp(t, other, BundleID)
	want := Found{State: Installed, Name: "ChatGPT", Version: "26.1218.51550", Path: other}
	if f := findBundle(places, []string{other}, anywhere); f != want {
		t.Fatalf("elsewhere: %+v", f)
	}
	want.Path = makeApp(t, old, BundleID)
	if f := findBundle(places, []string{other}, anywhere); f != want {
		t.Fatalf("the usual places come first: %+v", f)
	}
	// On a disk image, or in the trash.
	if f := findBundle(places, []string{other}, func(string) bool { return false }); f.State != Missing {
		t.Fatal(f)
	}
	// Something is there under its name and cannot be read: do not install another.
	odd := filepath.Join(dir, "Odd", "ChatGPT.app")
	if err := os.MkdirAll(odd, 0755); err != nil {
		t.Fatal(err)
	}
	if f := findBundle([]string{odd}, nil, anywhere); f != (Found{State: Unknown}) {
		t.Fatalf("%+v", f)
	}
	if f := findBundle([]string{odd, old}, nil, anywhere); f != want {
		t.Fatalf("%+v", f)
	}
	// The system lists an application whose details cannot be read, or one that is gone.
	if err := os.Remove(filepath.Join(other, "Contents", "Info.plist")); err != nil {
		t.Fatal(err)
	}
	if f := findBundle(nil, []string{filepath.Join(dir, "gone.app"), other}, anywhere); f != (Found{State: Installed, Name: "ChatGPT", Path: other}) {
		t.Fatalf("%+v", f)
	}
}

func TestTrash(t *testing.T) {
	for p, want := range map[string]bool{
		"/Users/a/.Trash/ChatGPT.app": true, "/Volumes/Disk/.Trashes/501/ChatGPT.app": true, "/Applications/ChatGPT.app": false,
	} {
		if inTrash(p) != want {
			t.Error(p)
		}
	}
}

func TestPackageVersion(t *testing.T) {
	for full, want := range map[string]string{
		"OpenAI.Codex_26.1218.6710.0_x64__2p2nqsd0c76g0":   "26.1218.6710.0",
		"OpenAI.Codex_26.1218.6710.0_arm64__2p2nqsd0c76g0": "26.1218.6710.0",
		"":        "",
		"strange": "",
	} {
		if got := packageVersion(full); got != want {
			t.Errorf("%q: %q", full, got)
		}
	}
}

// Whatever this computer has, looking must work and say so.
func TestFindHere(t *testing.T) {
	f := Find()
	t.Logf("%+v", f)
	switch f.State {
	case Installed:
		if f.Path == "" || f.Name == "" {
			t.Fatal("incomplete")
		}
	case Missing:
	default:
		t.Fatal("this computer cannot say")
	}
}

func TestOurs(t *testing.T) {
	m := &placer{uid: 501}
	if p := filepath.Join(m.stage("/Applications"), appName); !ours(p) || ours("/Applications/"+appName) {
		t.Fatal(p)
	}
}

// For a computer that is known to have it, see .github/workflows/install.yml.
func TestFindInstalled(t *testing.T) {
	want := os.Getenv("ACCTS_EXPECT_CHATGPT")
	if want == "" {
		t.Skip("ACCTS_EXPECT_CHATGPT is not set")
	}
	if f := Find(); f.State != Installed || !strings.HasPrefix(f.Version, want) {
		t.Fatalf("%+v", f)
	}
}
