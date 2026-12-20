package main

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
)

func TestRunWritesEveryAsset(t *testing.T) {
	out := t.TempDir()
	stale := filepath.Join(out, "darwin", "AppIcon.iconset", "stale.png")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(out); err != nil {
		t.Fatal(err)
	}
	checkPNG := func(path string, px int) {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		cfg, err := png.DecodeConfig(f)
		if err != nil || cfg.Width != px || cfg.Height != px {
			t.Errorf("%s: %v %dx%d, want %d", path, err, cfg.Width, cfg.Height, px)
		}
	}
	for _, n := range pngSizes {
		checkPNG(filepath.Join(out, "icons", fmt.Sprintf("icon-%d.png", n)), n)
	}
	for _, e := range iconset {
		checkPNG(filepath.Join(out, "darwin", "AppIcon.iconset", e.name), e.px)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale iconset entries must be removed (iconutil rejects unknown files)")
	}
	ico, err := os.ReadFile(filepath.Join(out, "windows", "app.ico"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := brand.ParseICO(ico)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(icoSizes) {
		t.Fatalf("app.ico has %d entries", len(entries))
	}
	for i, e := range entries {
		if e.Width != icoSizes[i] {
			t.Errorf("app.ico entry %d is %d px", i, e.Width)
		}
	}
	// Running twice is idempotent.
	if err := run(out); err != nil {
		t.Fatal(err)
	}
}
