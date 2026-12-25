package appinstall

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
)

// inShell is a Codex that only the person's own shell could name, see askShell.
var inShell atomic.Pointer[string]

// FindCodex looks for the Codex command line, whoever has installed it. It only
// looks at files. A program that is started from the Dock or by the system gets a
// short PATH, so the usual places are checked as well.
func FindCodex() Found {
	places := codexPlaces()
	if p := inShell.Load(); p != nil {
		if !filepath.IsAbs(*p) {
			return Found{State: Unknown, Path: *p}
		}
		places = append(places, *p)
	}
	for _, p := range places {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		st, err := os.Stat(p)
		if current := filepath.Join(standalone(codexHome()), "current"); err != nil &&
			(leadsTo(p, filepath.Join(current, "bin", filepath.Base(p))) || leadsTo(p, filepath.Join(current, filepath.Base(p)))) {
			continue // Somebody has deleted the folder of Codex, and this link to it has stayed.
		}
		if err != nil || st.IsDir() {
			return Found{State: Unknown, Path: p} // A link that leads nowhere belongs to somebody all the same.
		}
		return Found{State: Installed, Name: codexName, Path: p}
	}
	return Found{State: Missing}
}

func codexPlaces() (places []string) {
	home, _ := os.UserHomeDir()
	dirs := searchPath()
	names := []string{"codex"}
	if runtime.GOOS == "windows" {
		names = []string{"codex.exe", "codex.cmd", "codex.bat", "codex.ps1"}
		dirs = append(dirs, codexBin(), filepath.Join(os.Getenv("APPDATA"), "npm"))
	} else if home != "" {
		dirs = append(dirs, codexBin(), "/opt/homebrew/bin", "/usr/local/bin", filepath.Join(home, ".bun", "bin"), filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".volta", "bin"), filepath.Join(home, ".asdf", "shims"), filepath.Join(home, "Library", "pnpm"))
		more, _ := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin"))
		dirs = append(dirs, more...)
	}
	seen := []string{}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || slices.Contains(seen, dir) {
			continue
		}
		seen = append(seen, dir)
		for _, name := range names {
			places = append(places, filepath.Join(dir, name))
		}
	}
	return places
}
