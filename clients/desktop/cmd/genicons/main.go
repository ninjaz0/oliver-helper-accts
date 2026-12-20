// Command genicons renders every desktop icon asset from the vector brand mark
// (internal/brand), so the repository carries no binary icon files.
//
//	go run ./cmd/genicons -out build
//
// Outputs (all regenerated on every run):
//
//	<out>/icons/icon-<n>.png                 brand tile, n = 16 … 1024
//	<out>/windows/app.ico                    16/32/48/64/128/256 (go-winres input)
//	<out>/darwin/AppIcon.iconset/icon_*.png  macOS icon grid (iconutil -c icns input)
package main

import (
	"flag"
	"fmt"
	"image"
	"os"
	"path/filepath"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
)

var (
	pngSizes = []int{16, 32, 48, 64, 128, 256, 512, 1024}
	icoSizes = []int{16, 32, 48, 64, 128, 256}
)

// iconset entries required by iconutil: name → pixel size.
var iconset = []struct {
	name string
	px   int
}{
	{"icon_16x16.png", 16}, {"icon_16x16@2x.png", 32},
	{"icon_32x32.png", 32}, {"icon_32x32@2x.png", 64},
	{"icon_128x128.png", 128}, {"icon_128x128@2x.png", 256},
	{"icon_256x256.png", 256}, {"icon_256x256@2x.png", 512},
	{"icon_512x512.png", 512}, {"icon_512x512@2x.png", 1024},
}

func main() {
	out := flag.String("out", "build", "output directory")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "genicons:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	write := func(path string, data []byte) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o644)
	}

	for _, n := range pngSizes {
		if err := write(filepath.Join(out, "icons", fmt.Sprintf("icon-%d.png", n)), brand.PNG(brand.TileIcon(n))); err != nil {
			return err
		}
	}

	imgs := make([]image.Image, 0, len(icoSizes))
	for _, n := range icoSizes {
		imgs = append(imgs, brand.TileIcon(n))
	}
	ico, err := brand.EncodeICO(imgs)
	if err != nil {
		return err
	}
	if err := write(filepath.Join(out, "windows", "app.ico"), ico); err != nil {
		return err
	}

	set := filepath.Join(out, "darwin", "AppIcon.iconset")
	if err := os.RemoveAll(set); err != nil {
		return err
	}
	cache := map[int][]byte{}
	for _, e := range iconset {
		data, ok := cache[e.px]
		if !ok {
			data = brand.PNG(brand.MacIcon(e.px))
			cache[e.px] = data
		}
		if err := write(filepath.Join(set, e.name), data); err != nil {
			return err
		}
	}
	fmt.Printf("genicons: wrote %d PNGs, app.ico and %s\n", len(pngSizes), set)
	return nil
}
