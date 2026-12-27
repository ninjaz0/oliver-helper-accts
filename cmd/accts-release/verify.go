package main

import (
	"archive/zip"
	"bytes"
	"debug/buildinfo"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func verifyBundle(files map[string]bundleFile, version string, build int) error {
	for _, name := range []string{"Contents/Helpers/accts-agent", "Contents/MacOS/OliverACCTS"} {
		f, ok := files[name]
		if !ok || f.mode&0100 == 0 {
			return fmt.Errorf("缺少可执行文件: %s", name)
		}
		fat, err := macho.NewFatFile(bytes.NewReader(f.data))
		if err != nil {
			return fmt.Errorf("%s 需要通用 Mach-O: %w", name, err)
		}
		found := map[macho.Cpu]bool{}
		for _, arch := range fat.Arches {
			text := arch.Section("__text")
			if arch.Type != macho.TypeExec || arch.Cpu != arch.File.Cpu || text == nil || text.Size == 0 || uint64(arch.Offset)+uint64(arch.Size) > uint64(len(f.data)) || uint64(text.Offset)+text.Size > uint64(arch.Size) {
				return fmt.Errorf("%s Mach-O 结构无效", name)
			}
			// The linker ends a value of -X with a zero. What comes before it depends
			// on the layout. Both production binaries are built by Go with -X version/build
			// overrides. Check each slice independently, including the helper.
			slice := f.data[arch.Offset:][:arch.Size]
			info, err := buildinfo.Read(bytes.NewReader(slice))
			wantPath := "github.com/ninjaz0/oliver-helper-accts/clients/desktop"
			if name == "Contents/Helpers/accts-agent" {
				wantPath = "github.com/ninjaz0/oliver-helper-accts/cmd/accts-agent"
			}
			if err != nil || info.Path != wantPath || !bytes.Contains(slice, []byte(version+"\x00")) || !bytes.Contains(slice, []byte(strconv.Itoa(build)+"\x00")) {
				return fmt.Errorf("%s (%s) 缺少预期程序身份或版本 %s build %d", name, arch.Cpu, version, build)
			}
			found[arch.Cpu] = true
		}
		if !found[macho.CpuArm64] || !found[macho.CpuAmd64] {
			return fmt.Errorf("%s 需要 arm64 和 amd64", name)
		}
	}
	plist := files["Contents/Info.plist"].data
	if len(plist) == 0 {
		return errors.New("缺少 Contents/Info.plist")
	}
	cmd := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", "--", "-")
	cmd.Stdin = bytes.NewReader(plist)
	raw, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("无法使用 macOS plutil 解析 Info.plist: %w", err)
	}
	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf("Info.plist: %w", err)
	}
	for key, want := range map[string]string{"CFBundleIdentifier": "com.oliver.accts", "CFBundleExecutable": "OliverACCTS", "CFBundlePackageType": "APPL", "CFBundleShortVersionString": version, "CFBundleVersion": strconv.Itoa(build)} {
		if info[key] != want {
			return fmt.Errorf("Info.plist %s 应为 %q，实际 %v", key, want, info[key])
		}
	}
	return nil
}

// Verify exactly the bytes used for the compressed objects. A valid ad-hoc
// signature is sufficient here. The agent still decides update eligibility.
func verifySignature(stage string, files map[string]bundleFile) error {
	app := filepath.Join(stage, "OliverACCTS.app")
	for rel, f := range files {
		name := filepath.Join(app, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(name, f.data, os.FileMode(f.mode)); err != nil {
			return err
		}
		if err := os.Chmod(name, os.FileMode(f.mode)); err != nil {
			return err
		}
	}
	if msg, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", app).CombinedOutput(); err != nil {
		return fmt.Errorf("应用签名校验失败: %w %s", err, msg)
	}
	return nil
}

// Mount only staged bytes and compare every file, including signatures.
func verifyDMG(name string, files map[string]bundleFile) (result error) {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(-512, io.SeekEnd); err != nil {
		return errors.New("缺少 DMG 尾部")
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "koly" {
		return errors.New("无效的 UDIF DMG")
	}
	mount, err := os.MkdirTemp("", "accts-mount-*")
	if err != nil {
		return err
	}
	defer os.Remove(mount)
	const tool = "/usr/bin/hdiutil"
	if msg, err := exec.Command(tool, "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, name).CombinedOutput(); err != nil {
		return fmt.Errorf("挂载 DMG: %w %s", err, msg)
	}
	defer func() {
		if msg, err := exec.Command(tool, "detach", mount).CombinedOutput(); err != nil {
			result = errors.Join(result, fmt.Errorf("卸载 DMG: %w %s", err, msg))
		}
	}()
	actual, err := readBundle(filepath.Join(mount, "OliverACCTS.app"))
	if err != nil {
		return err
	}
	if len(actual) != len(files) {
		return errors.New("DMG 内应用文件数量不符")
	}
	for p, want := range files {
		if got := actual[p]; got.sum != want.sum || got.mode != want.mode {
			return fmt.Errorf("DMG 内应用与 -app 不一致: %s", p)
		}
	}
	return nil
}

func verifyWindows(name, arch, version string, build int) error {
	const maxExe = 256 << 20
	var data []byte
	switch filepath.Ext(name) {
	case ".msi":
		return verifyMSI(name, arch, version, build)
	case ".zip":
		z, err := zip.OpenReader(name)
		if err != nil {
			return err
		}
		defer z.Close()
		if len(z.File) != 1 || z.File[0].Name != "OliverACCTS.exe" || !z.File[0].Mode().IsRegular() {
			return errors.New("ZIP 必须仅含根目录下的 OliverACCTS.exe")
		}
		r, err := z.File[0].Open()
		if err != nil {
			return err
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, maxExe+1))
		if err != nil {
			return err
		}
	default:
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, maxExe+1))
		if err != nil {
			return err
		}
	}
	if len(data) > maxExe || !bytes.HasPrefix(data, []byte("MZ")) {
		return errors.New("Windows 程序超限或缺少 MZ 文件头")
	}
	p, err := pe.NewFile(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("PE: %w", err)
	}
	want := uint16(pe.IMAGE_FILE_MACHINE_AMD64)
	if arch == "arm64" {
		want = pe.IMAGE_FILE_MACHINE_ARM64
	}
	if p.Machine != want {
		return fmt.Errorf("PE 架构与 %s 不符 (Machine %#x)", arch, p.Machine)
	}
	h, ok := p.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || h.AddressOfEntryPoint == 0 || p.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || p.Characteristics&pe.IMAGE_FILE_DLL != 0 {
		return errors.New("需要 64 位 PE 可执行文件")
	}
	text := p.Section(".text")
	if text == nil || text.Characteristics&pe.IMAGE_SCN_MEM_EXECUTE == 0 || h.AddressOfEntryPoint < text.VirtualAddress || h.AddressOfEntryPoint-text.VirtualAddress >= text.Size || uint64(text.Offset)+uint64(text.Size) > uint64(len(data)) {
		return errors.New("PE 代码段或入口无效")
	}
	res := p.Section(".rsrc")
	if res == nil || uint64(res.Offset)+uint64(res.Size) > uint64(len(data)) {
		return errors.New("PE 缺少有效版本资源")
	}
	// VS_FIXEDFILEINFO starts with a signature and a structure version.
	b := data[res.Offset:][:res.Size]
	marker := []byte{0xbd, 0x04, 0xef, 0xfe, 0, 0, 1, 0}
	i := bytes.Index(b, marker)
	if i < 0 {
		return errors.New("PE 版本资源缺失")
	}
	core, _, _ := strings.Cut(version, "-")
	core, _, _ = strings.Cut(core, "+")
	// Validate every language variant of VERSIONINFO.
	for i >= 0 {
		if i+52 > len(b) {
			return errors.New("PE 版本资源不完整")
		}
		for _, off := range []int{i + 8, i + 16} {
			ms := binary.LittleEndian.Uint32(b[off:])
			ls := binary.LittleEndian.Uint32(b[off+4:])
			got := fmt.Sprintf("%d.%d.%d.%d", ms>>16, ms&65535, ls>>16, ls&65535)
			if got != fmt.Sprintf("%s.%d", core, build) {
				return fmt.Errorf("PE 版本 %s 与 %s build %d 不符", got, version, build)
			}
		}
		b = b[i+52:]
		i = bytes.Index(b, marker)
	}
	// The desktop build embeds the complete SemVer via -X main.AppVersion.
	if !bytes.Contains(data, []byte(version+"\x00")) {
		return fmt.Errorf("PE 缺少应用版本 %s", version)
	}
	return nil
}

// msiinfo (msitools) reads the database without executing the installer.
// Fail closed when the local tool cannot establish architecture or version.
func verifyMSI(name, arch, version string, build int) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1" {
		return errors.New("无效的 MSI 复合文档")
	}
	summary, err := exec.Command("msiinfo", "suminfo", name).Output()
	if err != nil {
		return fmt.Errorf("需要 msitools 校验 MSI 平台: %w", err)
	}
	platform := "x64"
	if arch == "arm64" {
		platform = "Arm64"
	}
	if !strings.Contains(strings.ToLower("\n"+string(summary)), "\ntemplate: "+strings.ToLower(platform)+";") {
		return fmt.Errorf("MSI 平台与 %s 不符", arch)
	}
	props, err := exec.Command("msiinfo", "export", name, "Property").Output()
	if err != nil {
		return fmt.Errorf("读取 MSI Property: %w", err)
	}
	for line := range strings.SplitSeq(string(props), "\n") {
		if strings.TrimSpace(line) == fmt.Sprintf("ProductVersion\t%s.%d", version, build) {
			return nil
		}
	}
	return fmt.Errorf("MSI ProductVersion 与 %s build %d 不符", version, build)
}
