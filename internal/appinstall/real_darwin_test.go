package appinstall

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// Does everything for real: OpenAI's address, the checks of the system and the
// folder for applications. Only for a Mac that is thrown away afterwards, see
// .github/workflows/install.yml.
func TestInstallForReal(t *testing.T) {
	if os.Getenv("ACCTS_DISPOSABLE_MAC") != "yes" {
		t.Skip("this is somebody's Mac")
	}
	if f := Find(); f.State != Missing {
		t.Fatalf("not a new Mac: %+v", f)
	}
	dir := t.TempDir()
	open := func() bool { return exec.Command("/usr/bin/pgrep", "-x", "ChatGPT").Run() == nil }
	client := func() *Job {
		j := NewJob(dir)
		j.Open = func(a string) error { t.Error("opens", a); return nil }
		j.Running = open
		j.Log = func(s string) { t.Log(s) }
		last := ""
		j.Changed = func(s State) {
			if s.Phase != last || s.Percent%20 == 0 {
				t.Logf("%s  %+v", time.Now().Format("15:04:05"), s)
			}
			last = s.Phase
		}
		j.Prepare()
		return j
	}
	j := client()
	j.Look()
	if !j.State().Wanted {
		t.Log("another Codex is here")
	}
	// Close it on the way, like somebody who shuts the computer down.
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Minute); j.State().Percent < 10 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	j.Close()
	if _, at := j.image.have(); at == 0 {
		t.Fatal("nothing left to go on with")
	}
	j = client()
	if s := j.State(); s.Phase != Failed || s.Retry != "继续下载" {
		t.Fatalf("%+v", s)
	}
	if err := j.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Minute); j.busy() && time.Now().Before(end); time.Sleep(time.Second) {
		j.Look()
	}
	if s := j.State(); s.Phase != Done {
		t.Fatalf("%+v", s)
	}
	f := Find()
	t.Logf("%+v", f)
	if f.State != Installed || f.Path != "/Applications/ChatGPT.app" {
		t.Fatal("not where it belongs")
	}
	if err := verify(t.Context(), f.Path); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) > 1 { // an empty mount point may stay
		t.Error("left behind:", left)
	}
	if exists(newPlacer(dir).stage("/Applications")) {
		t.Error("the stage is still there")
	}
	for _, args := range [][]string{{"/usr/bin/xattr", f.Path}, {"/usr/bin/codesign", "-dv", f.Path}, {"/usr/sbin/spctl", "-a", "-vv", f.Path}} {
		out, _ := exec.Command(args[0], args[1:]...).CombinedOutput()
		t.Logf("%v\n%s", args, out)
	}
	if err := j.OpenApp(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Minute); !open(); time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("it did not open")
		}
	}
}
