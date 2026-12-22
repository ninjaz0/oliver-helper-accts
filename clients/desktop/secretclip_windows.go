package main

import (
	"crypto/rand"
	"encoding/binary"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	clipUnicodeText = 13
	clipMoveable    = 0x0002
	clipZeroInit    = 0x0040
)

var (
	clipUser32   = windows.NewLazySystemDLL("user32.dll")
	clipKernel32 = windows.NewLazySystemDLL("kernel32.dll")

	clipOpen     = clipUser32.NewProc("OpenClipboard")
	clipClose    = clipUser32.NewProc("CloseClipboard")
	clipEmpty    = clipUser32.NewProc("EmptyClipboard")
	clipSetData  = clipUser32.NewProc("SetClipboardData")
	clipGetData  = clipUser32.NewProc("GetClipboardData")
	clipRegister = clipUser32.NewProc("RegisterClipboardFormatW")

	clipAlloc  = clipKernel32.NewProc("GlobalAlloc")
	clipFree   = clipKernel32.NewProc("GlobalFree")
	clipLock   = clipKernel32.NewProc("GlobalLock")
	clipUnlock = clipKernel32.NewProc("GlobalUnlock")
	clipSize   = clipKernel32.NewProc("GlobalSize")
	clipMove   = clipKernel32.NewProc("RtlMoveMemory")
)

func clipFormat(name string) uintptr {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	id, _, _ := clipRegister.Call(uintptr(unsafe.Pointer(p)))
	return id
}

// withClipboard runs fn with the clipboard open. Open and close must happen on
// one thread, and another program may hold the clipboard for a moment.
func withClipboard(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for until := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		if ok, _, _ := clipOpen.Call(0); ok != 0 {
			break
		}
		if time.Now().After(until) {
			return errCopy
		}
	}
	defer clipClose.Call()
	return fn()
}

func clipPut(format uintptr, data []byte) error {
	if format == 0 {
		return errCopy
	}
	h, _, _ := clipAlloc.Call(clipMoveable|clipZeroInit, uintptr(len(data)))
	if h == 0 {
		return errCopy
	}
	p, _, _ := clipLock.Call(h)
	if p == 0 {
		clipFree.Call(h)
		return errCopy
	}
	clipMove.Call(p, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	clipUnlock.Call(h)
	// The system owns the memory once this succeeds.
	if ok, _, _ := clipSetData.Call(format, h); ok == 0 {
		clipFree.Call(h)
		return errCopy
	}
	return nil
}

func clipRead(format uintptr) []byte {
	h, _, _ := clipGetData.Call(format)
	if h == 0 {
		return nil
	}
	n, _, _ := clipSize.Call(h)
	p, _, _ := clipLock.Call(h)
	if p == 0 || n == 0 {
		return nil
	}
	defer clipUnlock.Call(h)
	data := make([]byte, n)
	clipMove.Call(uintptr(unsafe.Pointer(&data[0])), p, n)
	return data
}

// setSecretClipboard keeps the text out of clipboard history (Win+V) and cloud
// sync. A random marker beside it identifies this copy when clearing.
func setSecretClipboard(text string) (uint64, error) {
	units, err := windows.UTF16FromString(text)
	if err != nil {
		return 0, errCopy
	}
	value := make([]byte, 0, 2*len(units))
	for _, u := range units {
		value = binary.LittleEndian.AppendUint16(value, u)
	}
	marker := make([]byte, 8)
	rand.Read(marker)
	err = withClipboard(func() error {
		if ok, _, _ := clipEmpty.Call(); ok == 0 {
			return errCopy
		}
		// The exclusions go first: without them the text is not offered at all.
		for _, f := range []struct {
			format uintptr
			data   []byte
		}{
			{clipFormat("ExcludeClipboardContentFromMonitorProcessing"), make([]byte, 4)},
			{clipFormat("CanIncludeInClipboardHistory"), make([]byte, 4)},
			{clipFormat("CanUploadToCloudClipboard"), make([]byte, 4)},
			{clipFormat("OliverACCTS.Secret"), marker},
			{clipUnicodeText, value},
		} {
			if err := clipPut(f.format, f.data); err != nil {
				clipEmpty.Call()
				return err
			}
		}
		return nil
	})
	return binary.LittleEndian.Uint64(marker), err
}

func clearSecretClipboard(token uint64) {
	_ = withClipboard(func() error {
		// The block may be larger than the marker written into it.
		if data := clipRead(clipFormat("OliverACCTS.Secret")); len(data) >= 8 && binary.LittleEndian.Uint64(data) == token {
			clipEmpty.Call()
		}
		return nil
	})
}
