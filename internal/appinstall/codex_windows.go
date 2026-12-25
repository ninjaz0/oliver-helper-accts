package appinstall

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const imageFileMachineARM64 = 0xaa64

// codexHere asks for the machine itself: this program may be the one for x64 on a
// computer with an Arm processor.
func codexHere() codexFiles {
	var process, native uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &process, &native); err == nil && native == imageFileMachineARM64 {
		return codexFiles{"aarch64-pc-windows-msvc", ".exe"}
	}
	return codexFiles{"x86_64-pc-windows-msvc", ".exe"}
}

func codexBin() string {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return ""
	}
	return filepath.Join(local, "Programs", "OpenAI", "Codex", "bin")
}

// codexLinks: the folder of the command is itself a link.
func codexLinks(bin, current string) []link {
	return []link{{bin, filepath.Join(current, "bin")}}
}

// Here OpenAI's installer adds nothing to what is in the archive.
func completeRelease(string) error { return nil }

const keepsHistory = false

func selection(string, string, string) (string, error) { return "", errors.ErrUnsupported }

func plainTarget(p string) string { return filepath.Clean(strings.TrimPrefix(p, `\??\`)) }

func sameTarget(a, b string) bool {
	return strings.EqualFold(plainTarget(a), b)
}

// linkFolderOrFile makes a junction. Unlike other links it needs no rights.
func linkFolderOrFile(target, path string) (err error) {
	if err := os.Mkdir(path, 0755); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(path))
		}
	}()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	// REPARSE_DATA_BUFFER for a mount point: the target as the system wants it, and
	// as people read it, both with a zero at the end.
	substitute, shown := utf16.Encode([]rune(`\??\`+target)), utf16.Encode([]rune(target))
	paths := append(append(append([]uint16{}, substitute...), 0), append(shown, 0)...)
	le := binary.LittleEndian
	buf := le.AppendUint32(nil, windows.IO_REPARSE_TAG_MOUNT_POINT)
	buf = le.AppendUint16(buf, uint16(8+2*len(paths)))
	buf = le.AppendUint16(buf, 0)
	buf = le.AppendUint16(buf, 0)
	buf = le.AppendUint16(buf, uint16(2*len(substitute)))
	buf = le.AppendUint16(buf, uint16(2*(len(substitute)+1)))
	buf = le.AppendUint16(buf, uint16(2*len(shown)))
	for _, c := range paths {
		buf = le.AppendUint16(buf, c)
	}
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
}

func writable(string) error { return nil } // Only trying tells, and it does so right away.

func quietCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

const (
	userEnvironment    = `Environment`
	machineEnvironment = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
)

// searchPath also reads the PATH that a new terminal will get. The one of this
// program is as old as the program.
func searchPath() []string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for _, from := range []struct {
		root registry.Key
		path string
	}{{registry.LOCAL_MACHINE, machineEnvironment}, {registry.CURRENT_USER, userEnvironment}} {
		k, err := registry.OpenKey(from.root, from.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		if v, _, err := k.GetStringValue("Path"); err == nil {
			if full, err := registry.ExpandString(v); err == nil {
				v = full
			}
			dirs = append(dirs, filepath.SplitList(v)...)
		}
		k.Close()
	}
	return dirs
}

// pathEdit adds a folder at the end of the PATH of this user.
type pathEdit struct {
	Key   string // below HKEY_CURRENT_USER
	Added string // exactly
	New   bool   // there was no PATH of this user
}

func planPath(_ context.Context, bin string) (*pathEdit, error) {
	return planPathIn(userEnvironment, bin)
}

func planPathIn(key, bin string) (*pathEdit, error) {
	if strings.ContainsAny(bin, `;"%`) {
		return nil, errors.New("the folder cannot be part of PATH")
	}
	e := &pathEdit{Key: key, Added: ";" + bin}
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	old, _, err := k.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return nil, err
	}
	e.New = err != nil
	for _, dir := range append(searchPath(), filepath.SplitList(old)...) {
		if strings.EqualFold(strings.TrimRight(dir, `\`), bin) {
			return nil, nil
		}
	}
	if old == "" || strings.HasSuffix(old, ";") {
		e.Added = bin
	}
	return e, nil
}

// apply keeps what is there letter for letter, with its variables.
func (e *pathEdit) apply() error {
	return e.change(func(old string) (string, bool) { return old + e.Added, true })
}

func (e *pathEdit) undo() error {
	return e.change(func(old string) (string, bool) {
		if before, ok := strings.CutSuffix(old, e.Added); ok {
			return before, true
		}
		// Something was added behind it.
		before, after, ok := strings.Cut(old, e.Added+";")
		if strings.HasPrefix(e.Added, ";") {
			after = ";" + after
		}
		return before + after, ok
	})
}

func (e *pathEdit) change(edit func(old string) (string, bool)) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, e.Key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	old, kind, err := k.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	next, ok := edit(old)
	switch {
	case !ok:
		return nil
	case next == "" && e.New:
		err = k.DeleteValue("Path")
	case kind == registry.SZ:
		err = k.SetStringValue("Path", next)
	default:
		err = k.SetExpandStringValue("Path", next)
	}
	if err == nil {
		tellPath()
	}
	return err
}

var sendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// tellPath has the desktop read the PATH again, so that terminals which are opened
// from now on know it.
func tellPath() {
	const broadcast, settingChange, abortIfHung = 0xffff, 0x001a, 0x0002
	name, _ := windows.UTF16PtrFromString("Environment")
	_, _, _ = sendMessageTimeout.Call(broadcast, settingChange, 0, uintptr(unsafe.Pointer(name)), abortIfHung, 2000, 0)
}
