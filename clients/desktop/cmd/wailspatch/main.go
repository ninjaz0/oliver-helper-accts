// Command wailspatch prepares a build for Windows in which Wails adds its own
// headers only to requests for the pages of this app. It writes a changed copy of
// Wails and a go.mod that uses it, for `go build -modfile`.
//
// Without it, every request of a window carries the number of that window and a
// changed User-Agent, also on its way to other sites. There, the User-Agent no
// longer matches the one that scripts see, which OpenAI's sign-in may refuse.
//
// It also lets the sign-in window lay a cover over its page: the page keeps the
// size, or begins below the bar, that the window has noted in its properties.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	module = "github.com/wailsapp/wails/v3"
	source = "pkg/application/webview_window_windows.go"
	sizing = "internal/webview2/pkg/edge/chromium.go"
)

func main() {
	out := flag.String("out", "", "directory for the copy and go.mod")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	if out == "" {
		return errors.New("-out is required")
	}
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	// Unlike `go list`, this also gets it on a computer that has not built the
	// client before.
	found, err := exec.Command("go", "mod", "download", "-json", module).Output()
	var wails struct{ Dir, Error string }
	if e := json.Unmarshal(found, &wails); e != nil || wails.Dir == "" {
		return fmt.Errorf("find Wails: %w", errors.Join(err, e, errors.New(wails.Error)))
	}
	copied := filepath.Join(out, "wails")
	if err = os.CopyFS(copied, os.DirFS(wails.Dir)); err != nil {
		return err
	}
	file := filepath.Join(copied, filepath.FromSlash(source))
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	patched, err := patch(string(raw))
	if err != nil {
		return err
	}
	if err = os.WriteFile(file, []byte(patched), 0644); err != nil {
		return err
	}
	file = filepath.Join(copied, filepath.FromSlash(sizing))
	if raw, err = os.ReadFile(file); err != nil {
		return err
	}
	if patched, err = patchSize(string(raw)); err != nil {
		return err
	}
	if err = os.WriteFile(file, []byte(patched), 0644); err != nil {
		return err
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		if raw, err = os.ReadFile(filepath.Join(root(), name)); err != nil {
			return err
		}
		if name == "go.mod" {
			raw = fmt.Appendf(raw, "\nreplace %s => %s\n", module, strconv.Quote(copied))
		}
		if err = os.WriteFile(filepath.Join(out, name), raw, 0644); err != nil {
			return err
		}
	}
	return nil
}

// root is the desktop module, wherever in it this runs.
func root() string {
	mod, _ := exec.Command("go", "env", "GOMOD").Output()
	return filepath.Dir(strings.TrimSpace(string(mod)))
}

// patch moves the lines that add the headers behind those that let requests for
// other sites pass.
func patch(s string) (string, error) {
	const (
		first  = "\t// Setting the UserAgent on the CoreWebView2Settings clears the whole default UserAgent"
		last   = "\t\treqHeaders.Release()\n\t}\n\n"
		passed = "\twebviewRequest, err := webview.NewRequest(\n"
	)
	for _, mark := range []string{first, last, passed} {
		if n := strings.Count(s, mark); n != 1 {
			return "", fmt.Errorf("Wails has changed, look at processRequest in %s again: found %q %d times", source, strings.TrimSpace(mark), n)
		}
	}
	i, j := strings.Index(s, first), strings.Index(s, last)+len(last)
	block := s[i:j]
	rest := s[:i] + s[j:]
	k := strings.Index(rest, passed)
	if i > j || k < i || !strings.Contains(rest[i:k], `strings.HasPrefix(reqUri.Host, "wails.localhost")`) {
		return "", fmt.Errorf("Wails has changed, look at processRequest in %s again", source)
	}
	return rest[:k] + block + rest[k:], nil
}

// patchSize has a page keep to the properties of its window, if it has any.
func patchSize(s string) (string, error) {
	const (
		begin = "func (e *Chromium) ResizeWithBounds(bounds *Rect) {\n\tif e.hwnd == 0 {\n\t\treturn\n\t}\n"
		added = `
	bounds.Top += pageProp(e.hwnd, "AcctsPageTop")
	if w, h := pageProp(e.hwnd, "AcctsPageWidth"), pageProp(e.hwnd, "AcctsPageHeight"); w > 0 && h > 0 {
		bounds.Left += pageProp(e.hwnd, "AcctsPageLeft")
		bounds.Right, bounds.Bottom = bounds.Left+w, bounds.Top+h
	}
`
		helper = `
var getPageProp = windows.NewLazySystemDLL("user32.dll").NewProc("GetPropW")

func pageProp(window uintptr, name string) int32 {
	n, _ := windows.UTF16PtrFromString(name)
	v, _, _ := getPageProp.Call(window, uintptr(unsafe.Pointer(n)))
	return int32(v)
}
`
	)
	if n := strings.Count(s, begin); n != 1 {
		return "", fmt.Errorf("Wails has changed, look at ResizeWithBounds in %s again: found it %d times", sizing, n)
	}
	return strings.Replace(s, begin, begin+added, 1) + helper, nil
}
