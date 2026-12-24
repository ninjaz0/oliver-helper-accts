//go:build windows

package appinstall

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32              = windows.NewLazySystemDLL("kernel32.dll")
	getPackagesByFamily   = kernel32.NewProc("GetPackagesByPackageFamily")
	getPackagePathByName  = kernel32.NewProc("GetPackagePathByFullName")
	errInsufficientBuffer = uintptr(windows.ERROR_INSUFFICIENT_BUFFER)
)

func find() Found {
	// Unpacked copies, the only ones that used to be looked for.
	local := os.Getenv("LOCALAPPDATA")
	for _, name := range []string{"ChatGPT", "Codex"} {
		if p := filepath.Join(local, "Programs", name, name+".exe"); local != "" && exists(p) {
			return Found{State: Installed, Name: name, Path: p}
		}
	}
	result := Found{State: Missing}
	for _, family := range Families {
		names, ok := packagesOf(family)
		if !ok {
			result.State = Unknown
		}
		for _, full := range names {
			if packageThere(full) {
				return Found{State: Installed, Name: "ChatGPT", Version: packageVersion(full), Path: `shell:AppsFolder\` + family + "!App"}
			}
		}
	}
	return result
}

// packagesOf lists the packages of a family that are registered for this user.
func packagesOf(family string) (names []string, ok bool) {
	if getPackagesByFamily.Find() != nil {
		return nil, false
	}
	name, err := windows.UTF16PtrFromString(family)
	if err != nil {
		return nil, false
	}
	var count, size uint32
	r, _, _ := getPackagesByFamily.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&count)), 0, uintptr(unsafe.Pointer(&size)), 0)
	// An update can change the length in between.
	for try := 0; r == errInsufficientBuffer && count > 0 && size > 0 && try < 4; try++ {
		list, text := make([]*uint16, count), make([]uint16, size)
		r, _, _ = getPackagesByFamily.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&list[0])),
			uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&text[0])))
		if r != 0 {
			continue
		}
		for start, i := 0, 0; i < len(text); i++ {
			if text[i] == 0 {
				if i > start {
					names = append(names, windows.UTF16ToString(text[start:i]))
				}
				start = i + 1
			}
		}
	}
	return names, r == 0
}

// packageThere leaves out a package whose files are certainly gone. It is
// registered, so any doubt counts for it.
func packageThere(full string) bool {
	name, err := windows.UTF16PtrFromString(full)
	if err != nil {
		return false
	}
	var path [windows.MAX_LONG_PATH]uint16
	n := uint32(len(path))
	r, _, _ := getPackagePathByName.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&path[0])))
	if r != 0 {
		return windows.Errno(r) != windows.ERROR_NOT_FOUND
	}
	_, err = os.Stat(windows.UTF16ToString(path[:]))
	return err == nil || !os.IsNotExist(err)
}
