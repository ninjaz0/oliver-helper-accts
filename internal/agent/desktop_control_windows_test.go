//go:build windows

package agent

import (
	"debug/pe"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The test program plays ChatGPT when it is started with this variable set.
const fixtureEnv = "ACCTS_TEST_CHATGPT"

func init() {
	if mode := os.Getenv(fixtureEnv); mode != "" {
		runDesktopFixture(mode)
		os.Exit(0)
	}
}

func runDesktopFixture(mode string) {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "child":
			_, _ = io.Copy(io.Discard, os.Stdin) // Ends with its parent.
		case "slow-child":
			_, _ = io.Copy(io.Discard, os.Stdin)
			// Models the embedded codex app-server flushing briefly after main exits.
			time.Sleep(300 * time.Millisecond)
		case "very-slow-child":
			_, _ = io.Copy(io.Discard, os.Stdin)
			time.Sleep(25 * time.Second) // Outlasts the main process even on a busy machine.
		default:
			time.Sleep(time.Minute)
		}
		return
	}
	event := func(name string) {
		f, _ := os.OpenFile(filepath.Join(dir, "events"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		_, _ = f.WriteString(name + "\n")
		f.Close()
	}
	// Only this fixture observes the stop file. In particular, teardown must
	// never kill other processes discovered by the production probe.
	go func() {
		for {
			if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
				os.Exit(0)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	var pipes []io.WriteCloser
	defer runtime.KeepAlive(&pipes)
	backendArg := "child"
	switch mode {
	case "slow-backend":
		backendArg = "slow-child"
	case "very-slow-backend":
		backendArg = "very-slow-child"
	}
	for _, args := range [][]string{{exe, "child"}, {filepath.Join(dir, "resources", "codex.exe"), backendArg}} {
		child := exec.Command(args[0], args[1:]...)
		stdin, err := child.StdinPipe()
		if err != nil || child.Start() != nil {
			os.Exit(1)
		}
		pipes = append(pipes, stdin)
	}
	// A window belongs to the thread that created it.
	runtime.LockOSThread()
	user32 := windows.NewLazySystemDLL("user32.dll")
	call := func(name string, args ...uintptr) uintptr {
		r, _, _ := user32.NewProc(name).Call(args...)
		return r
	}
	class, _ := windows.UTF16PtrFromString("Chrome_WidgetWin_1")
	wndClass := struct { // WNDCLASSEXW
		size, style                        uint32
		proc                               uintptr
		classExtra, windowExtra            int32
		instance, icon, cursor, background uintptr
		menu, name                         *uint16
		smallIcon                          uintptr
	}{name: class}
	wndClass.size = uint32(unsafe.Sizeof(wndClass))
	wndClass.proc = windows.NewCallback(func(w, message, wParam, lParam uintptr) uintptr {
		switch message {
		case 0x0010: // WM_CLOSE
			event("hidden")
			call("ShowWindow", w, windows.SW_HIDE)
			return 0
		case wmQueryEndSession:
			event("asked")
			if mode == "refuse" || lParam != endSessionCloseApp {
				return 0
			}
			return 1
		case wmEndSession:
			if wParam == 0 {
				event("kept")
			} else if event("told"); mode == "quit" || mode == "slow-backend" || mode == "very-slow-backend" {
				os.Exit(0)
			}
			return 0
		}
		return call("DefWindowProcW", w, message, wParam, lParam)
	})
	call("RegisterClassExW", uintptr(unsafe.Pointer(&wndClass)))
	const overlappedWindow, visible = 0x00CF0000, 0x10000000
	if call("CreateWindowExW", 0, uintptr(unsafe.Pointer(class)), 0, overlappedWindow|visible, 0, 0, 300, 200, 0, 0, 0, 0) == 0 {
		os.Exit(1)
	}
	event("ready")
	if mode == "frozen" {
		time.Sleep(time.Minute)
	}
	var message [48]byte // MSG
	for call("GetMessageW", uintptr(unsafe.Pointer(&message[0])), 0, 0, 0) != 0 {
		call("DispatchMessageW", uintptr(unsafe.Pointer(&message[0])))
	}
}

type desktopFixture struct {
	*windowsDesktopController
	dir, exe string
}

// newDesktopFixture lays out an unpacked copy of the app. Its controller can
// only see this folder, never the ChatGPT of whoever runs the tests.
func newDesktopFixture(t *testing.T) desktopFixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := desktopFixture{dir: dir, exe: filepath.Join(dir, "ChatGPT.exe")}
	f.windowsDesktopController = &windowsDesktopController{
		// Processes built with the race detector take seconds to go away on a
		// busy CI machine. The app itself gets 15 seconds, see TestWindowsDesktopIdentity.
		answer: 5 * time.Second, exit: 15 * time.Second, open: 30 * time.Second,
		app: func(h windows.Handle) (string, error) {
			app, err := desktopApp(h)
			if !strings.EqualFold(app, f.exe) {
				app = ""
			}
			return app, err
		},
		trust: func(app string) bool {
			return strings.EqualFold(app, f.exe)
		},
	}
	copyTestProgram(t, f.exe, pe.IMAGE_SUBSYSTEM_WINDOWS_GUI)
	copyTestProgram(t, filepath.Join(dir, "resources", "codex.exe"), pe.IMAGE_SUBSYSTEM_WINDOWS_CUI)
	t.Cleanup(func() { f.stopFixture(t, 0) })
	return f
}

func (f desktopFixture) stopFixture(t *testing.T, remaining int) {
	t.Helper()
	stop := filepath.Join(f.dir, "stop")
	if err := os.WriteFile(stop, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// A process has an exit code slightly before its handle is signalled, which
	// is what the controller goes by.
	for end := time.Now().Add(60 * time.Second); f.count(t) > remaining || hasPendingWindowsBackends(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("fixture did not exit")
		}
	}
	if err := os.Remove(stop); err != nil {
		t.Fatal(err)
	}
}

// Only the subsystem in its header tells the desktop app from the CLI.
func copyTestProgram(t *testing.T, path string, subsystem uint16) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint16(image[binary.LittleEndian.Uint32(image[60:])+24+68:], subsystem)
	if err = errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, image, 0700)); err != nil {
		t.Fatal(err)
	}
}

func (f desktopFixture) events() string {
	raw, _ := os.ReadFile(filepath.Join(f.dir, "events"))
	return strings.Join(strings.Fields(string(raw)), " ")
}

func (f desktopFixture) waitEvents(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); f.events() != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("events %q, want %q", f.events(), want)
		}
	}
}

func (f desktopFixture) start(t *testing.T, mode string) {
	t.Helper()
	t.Setenv(fixtureEnv, mode)
	_ = os.Remove(filepath.Join(f.dir, "events"))
	if err := f.Relaunch([]DesktopApp{{Path: f.exe}}); err != nil {
		t.Fatal(err)
	}
	f.waitEvents(t, "ready")
}

// count returns how many processes run from the fixture's folder.
func (f desktopFixture) count(t *testing.T) int {
	t.Helper()
	list, err := listProcesses()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range list {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			continue
		}
		var path [windows.MAX_LONG_PATH]uint16
		size := uint32(len(path))
		if windows.QueryFullProcessImageName(h, 0, &path[0], &size) == nil && processAlive(int(e.ProcessID)) &&
			strings.HasPrefix(strings.ToLower(windows.UTF16ToString(path[:])), strings.ToLower(f.dir)+string(os.PathSeparator)) {
			n++
		}
		windows.CloseHandle(h)
	}
	return n
}

func TestWindowsDesktopRestart(t *testing.T) {
	f := newDesktopFixture(t)
	if apps, err := f.StopRunning(true); len(apps) != 0 || err != nil || f.Starting() != 0 {
		t.Fatal("closed an app that is not running", apps, err, f.Starting())
	}
	// The user's own CLI is the same program as the app's backend.
	cli := newHiddenCommand(t.Context(), filepath.Join(f.dir, "resources", "codex.exe"), "child")
	cli.Env = append(os.Environ(), fixtureEnv+"=cli")
	cliIn, err := cli.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cliIn.Close(); _ = cli.Wait() }()

	for _, tc := range []struct {
		mode, events     string
		interrupt, stops bool
	}{
		{"quit", "ready hidden", false, false},
		{"quit", "ready hidden asked told", true, true},
		{"slow-backend", "ready hidden asked told", true, true},
		{"linger", "ready hidden asked told", true, false},
		{"refuse", "ready hidden asked kept", true, false},
		{"frozen", "ready", true, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			// One failure must not leave its processes to the next case.
			t.Cleanup(func() { f.stopFixture(t, 1) })
			begin := time.Now()
			f.start(t, tc.mode)
			if left := f.Starting(); left > desktopStart || left == 0 && time.Since(begin) < desktopStart {
				t.Fatal("wrong time since the start", left)
			}
			if n := f.count(t); n != 4 {
				t.Fatalf("%d processes, want the app, its renderer, its backend and the CLI", n)
			}
			mains, others, err := f.find()
			closeHandles(slices.Concat(mains, others))
			if err != nil || len(mains) != 1 || len(others) != 2 {
				t.Fatalf("found %d apps and %d of their processes: %v", len(mains), len(others), err)
			}
			if tc.mode != "frozen" {
				// Closing the window leaves the app running, only hidden.
				for _, w := range topWindows(mains) {
					_, _, _ = windows.NewLazySystemDLL("user32.dll").NewProc("PostMessageW").Call(uintptr(w), 0x0010, 0, 0)
				}
				f.waitEvents(t, "ready hidden")
			}
			apps, err := f.StopRunning(tc.interrupt)
			if got := f.events(); got != tc.events {
				t.Errorf("events %q, want %q", got, tc.events)
			}
			if !tc.stops {
				if len(apps) != 0 || !errors.Is(err, errDesktopBusy) || f.count(t) != 4 {
					t.Fatalf("apps %v, error %v, %d processes", apps, err, f.count(t))
				}
				f.stopFixture(t, 1) // The separately launched CLI stays alive.
				return
			}
			if err != nil || len(apps) != 1 || !strings.EqualFold(apps[0].Path, f.exe) {
				t.Fatal("did not stop the app", apps, err)
			}
			if n := f.count(t); n != 1 || !processAlive(cli.Process.Pid) {
				t.Fatalf("%d processes left, want only the CLI", n)
			}
			_ = os.Remove(filepath.Join(f.dir, "events"))
			if err := f.Relaunch(apps); err != nil {
				t.Fatal(err)
			}
			f.waitEvents(t, "ready")
			if err := f.Relaunch(apps); err != nil || f.count(t) != 4 {
				t.Fatal("opened a second copy", err)
			}
			if apps, err := f.StopRunning(true); err != nil || len(apps) != 1 {
				t.Fatal("reopened app was not found again", apps, err)
			}
		})
	}
}

func TestWindowsDesktopTrust(t *testing.T) {
	for _, pfn := range []string{
		`shell:AppsFolder\OpenAI.Codex_2p2nqsd0c76g0!App`,
		`shell:AppsFolder\OpenAI.CodexBeta_2p2nqsd0c76g0!App`,
	} {
		if !desktopTrusted(pfn) {
			t.Errorf("official package %q rejected", pfn)
		}
	}
	for _, bad := range []string{
		`shell:AppsFolder\OpenAI.ChatGPT-Desktop_2p2nqsd0c76g0!App`,
		`shell:AppsFolder\OpenAI.Codex_2p2nqsd0c76g0!Other`,
		`shell:AppsFolder\Evil.Codex_0000000000000!App`,
		filepath.Join(t.TempDir(), "ChatGPT.exe"),
	} {
		if desktopTrusted(bad) {
			t.Errorf("untrusted target %q accepted", bad)
		}
	}

	// An unsigned unpacked copy must neither be closed nor relaunched by default trust.
	f := newDesktopFixture(t)
	f.start(t, "quit")
	f.trust = desktopTrusted
	if apps, err := f.StopRunning(true); len(apps) != 0 || !errors.Is(err, errDesktopBusy) {
		t.Fatalf("stopped untrusted app: apps=%v err=%v", apps, err)
	}
	if got := f.events(); got != "ready" {
		t.Fatalf("sent quit messages to untrusted app: %q", got)
	}
	f.stopFixture(t, 0)
	if err := f.Relaunch([]DesktopApp{{Path: f.exe}}); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("relaunched untrusted app: %v", err)
	}
}

// Other programs called ChatGPT, such as ChatGPT Classic, do not use the Codex
// login. They must neither block a change of account nor be closed for it.
func TestWindowsDesktopIdentity(t *testing.T) {
	if _, ok := DefaultDesktopController().(noopDesktopController); !ok {
		t.Fatal("tests can close the ChatGPT of whoever runs them")
	}
	ctrl, ok := newPlatformDesktopController().(*windowsDesktopController)
	if !ok || ctrl.exit < 15*time.Second {
		t.Fatalf("unexpected Windows controller: %#v", ctrl)
	}
	t.Setenv(fixtureEnv, "cli")
	dir := t.TempDir()
	desktop := filepath.Join(dir, "app", "CoDeX.exe")
	copyTestProgram(t, desktop, pe.IMAGE_SUBSYSTEM_WINDOWS_GUI)
	backend := filepath.Join(dir, "app", "resources", "codex.exe")
	copyTestProgram(t, backend, pe.IMAGE_SUBSYSTEM_WINDOWS_CUI)
	other := filepath.Join(dir, "other", "ChatGPT.exe")
	copyTestProgram(t, other, pe.IMAGE_SUBSYSTEM_WINDOWS_GUI)
	alreadyRunning := isPlatformDesktopAppRunning()
	for exe, want := range map[string]string{desktop: desktop, backend: "", other: ""} {
		t.Run(filepath.Base(exe), func(t *testing.T) {
			cmd := newHiddenCommand(t.Context(), exe, "child")
			if a := cmd.SysProcAttr; a == nil || !a.HideWindow || a.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
				t.Fatal("could create a console window")
			}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = stdin.Close()
					_ = cmd.Wait()
				}
			}()
			pid := cmd.Process.Pid
			if !processAlive(pid) {
				t.Fatal("started fixture not reported alive")
			}
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(h)
			got, err := desktopApp(h)
			if err != nil || !sameFile(got, want) {
				t.Fatalf("identified as %q, want %q: %v", got, want, err)
			}
			// A real desktop app may also be open on a developer's machine.
			if !alreadyRunning && isPlatformDesktopAppRunning() != (want != "") {
				t.Fatal("desktop presence does not match", exe)
			}
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if processAlive(pid) {
				t.Fatal("test process still active after EOF")
			}
		})
	}
}

func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	x, xErr := os.Stat(a)
	y, yErr := os.Stat(b)
	return xErr == nil && yErr == nil && os.SameFile(x, y)
}

// Regression for Round 2 #2: even when StopRunning(false) refuses to interrupt
// the running desktop app, backend handles must be retained so that if the user
// manually exits ChatGPT (Ctrl+Q), we still wait for its flushing codex.exe.
func TestWindowsManualQuitWaitsForSlowBackend(t *testing.T) {
	f := newDesktopFixture(t)
	f.start(t, "very-slow-backend")
	if n := f.count(t); n != 3 {
		t.Fatalf("started %d fixture processes, want 3", n)
	}
	if apps, err := f.StopRunning(false); len(apps) != 0 || !errors.Is(err, errDesktopBusy) {
		t.Fatalf("StopRunning(false) = (%v, %v), want (nil, errDesktopBusy)", apps, err)
	}
	// Simulate manual Ctrl+Q: main process exits immediately while very-slow-child goes on.
	stopPath := filepath.Join(f.dir, "stop")
	if err := os.WriteFile(stopPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Wait until main has exited (process count drops below 3) while slow backend is still running.
	for end := time.Now().Add(15 * time.Second); f.count(t) >= 3; time.Sleep(15 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("main fixture did not exit on stop signal")
		}
	}
	_ = os.Remove(stopPath)
	if !hasPendingWindowsBackends() {
		t.Fatal("lost retained backend handle after manual main exit")
	}
	f.exit = 400 * time.Millisecond
	if apps, err := f.StopRunning(false); len(apps) != 0 || !errors.Is(err, errDesktopBusy) {
		t.Fatalf("StopRunning(false) while slow backend flushing = (%v, %v), want errDesktopBusy", apps, err)
	}
	if err := f.Relaunch([]DesktopApp{{Path: f.exe}}); !errors.Is(err, errDesktopBusy) {
		t.Fatalf("Relaunch while slow backend flushing = %v, want errDesktopBusy", err)
	}
	// Wait for the slow backend to finish flushing and exit cleanly.
	for end := time.Now().Add(60 * time.Second); hasPendingWindowsBackends(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("pending backend handle never cleared after exit")
		}
	}
	if apps, err := f.StopRunning(false); len(apps) != 0 || err != nil {
		t.Fatalf("StopRunning(false) after backend exit = (%v, %v), want (nil, nil)", apps, err)
	}
}

// Regression for Round 2 #3: when the embedded backend exceeds StopRunning's
// exit budget after main exits, StopRunning retains the backend handle and
// Relaunch refuses to reopen ChatGPT until the old backend actually exits.
func TestWindowsBackendTimeoutBlocksRelaunch(t *testing.T) {
	f := newDesktopFixture(t)
	f.start(t, "very-slow-backend")
	f.exit = 12 * time.Second // Enough for the main process, not for its backend.
	apps, err := f.StopRunning(true)
	if len(apps) != 1 || !errors.Is(err, errDesktopBusy) {
		t.Fatalf("StopRunning(true) with backend timeout = (%v, %v), want (1 app, errDesktopBusy)", apps, err)
	}
	if !hasPendingWindowsBackends() {
		t.Fatal("backend timeout did not retain pending backend handle")
	}
	if err := f.Relaunch(apps); !errors.Is(err, errDesktopBusy) {
		t.Fatalf("Relaunch succeeded while timed-out backend was alive: %v", err)
	}
	for end := time.Now().Add(60 * time.Second); hasPendingWindowsBackends(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed-out backend never exited")
		}
	}
	_ = os.Remove(filepath.Join(f.dir, "events"))
	if err := f.Relaunch(apps); err != nil {
		t.Fatalf("Relaunch failed after timed-out backend exited: %v", err)
	}
	f.waitEvents(t, "ready")
}
