package main

import (
	"archive/zip"
	"bytes"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

var releaseKeys = func() ([]update.ReleaseKey, error) { return update.BuiltinKeys(), update.CheckBuiltinKeys() }

// selfUpdateFile is what accts-sign signs.
func selfUpdateFile(build int) string { return fmt.Sprintf("release-%d.json", build) }

var readBuildInfo = buildinfo.Read

// patchedWails reports whether a program was built with the copy of Wails that
// clients/desktop/cmd/wailspatch makes. The plain one tells every site of a
// window about itself, OpenAI's sign-in among them.
func patchedWails(info *debug.BuildInfo) bool {
	for _, m := range info.Deps {
		if m.Path == "github.com/wailsapp/wails/v3" {
			return m.Replace != nil && path.Base(filepath.ToSlash(m.Replace.Path)) == "wails" && m.Replace.Version == "(devel)"
		}
	}
	return false
}

const maxProgram = 256 << 20

// readProgram loads the Windows program from the downloaded archive or directly.
func readProgram(name string) (map[string]bundleFile, error) {
	var data []byte
	var err error
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip":
		z, e := zip.OpenReader(name)
		if e != nil {
			return nil, e
		}
		defer z.Close()
		if len(z.File) != 1 || z.File[0].Name != update.WindowsProgram {
			return nil, fmt.Errorf("%s 必须仅含 %s", name, update.WindowsProgram)
		}
		r, e := z.File[0].Open()
		if e != nil {
			return nil, e
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, maxProgram+1))
	case ".exe":
		data, err = os.ReadFile(name)
	default:
		return nil, errors.New("自动更新只支持 .zip 或 .exe 的 Windows 程序")
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > update.MaxDeltaTarget {
		return nil, fmt.Errorf("%s 大小无效", name)
	}
	return map[string]bundleFile{update.WindowsProgram: {rel: update.WindowsProgram, mode: 0755, data: data, sum: sha256Hex(data)}}, nil
}

func windowsPrograms(o options) map[string]string {
	list := map[string]string{}
	for arch, name := range map[string]string{"amd64": o.winAMD64, "arm64": o.winARM64} {
		if name != "" {
			list[arch] = name
		}
	}
	return list
}

// verifyKeys makes sure that whatever users are going to run can be updated: a
// program without the release keys never installs anything by itself.
func verifyKeys(o options, files map[string]bundleFile) error {
	keys, err := releaseKeys()
	if err != nil {
		return err
	}
	check := func(name string, data []byte) error {
		if bytes.Contains(data, []byte("oliver-accts-trial")) {
			return fmt.Errorf("%s 是演练用的试验版，不能发布", name)
		}
		if err := update.CheckEmbeddedKeys(data, keys); err != nil {
			return fmt.Errorf("%s %w，请用当前源码重新构建", name, err)
		}
		return nil
	}
	if !o.windowsOnly {
		for _, program := range []string{"Contents/MacOS/OliverACCTS", "Contents/Helpers/accts-agent"} {
			if err := check(program, files[program].data); err != nil {
				return err
			}
		}
	}
	for arch, name := range windowsPrograms(o) {
		program, err := readProgram(name)
		if err != nil {
			return err
		}
		data := program[update.WindowsProgram].data
		if err := check("Windows "+arch, data); err != nil {
			return err
		}
		info, err := readBuildInfo(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("Windows %s: %w", arch, err)
		}
		if !patchedWails(info) {
			return fmt.Errorf("Windows %s 没有去掉 Wails 发给其他网站的标记，请用 clients/desktop/scripts/build-windows.sh 构建", arch)
		}
	}
	return nil
}

// describeSelfUpdate stores what clients need to update themselves. Nothing is
// offered to anybody before it is signed, uploaded and pushed in the console.
func describeSelfUpdate(o options, m update.ReleaseManifest, stdout io.Writer) (*update.Release, error) {
	r := &update.Release{Product: update.Product, Version: m.Version, Build: m.Build, PublishedAt: m.PublishedAt, Notes: m.Notes, MinBuild: o.minBuild, MacOS: m.MacOS}
	for arch, name := range windowsPrograms(o) {
		program, err := readProgram(name)
		if err != nil {
			return nil, err
		}
		b := &update.BundleRelease{}
		if b.Files, err = storeFiles(o.out, program); err != nil {
			return nil, err
		}
		if o.prevDir != "" {
			if b.Deltas, _, err = buildDeltas(o, m.Version, filepath.Join("windows-"+arch, update.WindowsProgram), program, b.Files, stdout); err != nil {
				return nil, err
			}
		}
		if r.Windows == nil {
			r.Windows = map[string]*update.BundleRelease{}
		}
		r.Windows[arch] = b
	}
	return r, r.Validate()
}
