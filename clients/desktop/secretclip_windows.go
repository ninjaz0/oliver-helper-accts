package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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

	clipHas      = clipUser32.NewProc("IsClipboardFormatAvailable")
	clipOpen     = clipUser32.NewProc("OpenClipboard")
	clipClose    = clipUser32.NewProc("CloseClipboard")
	clipEmpty    = clipUser32.NewProc("EmptyClipboard")
	clipSetData  = clipUser32.NewProc("SetClipboardData")
	clipGetData  = clipUser32.NewProc("GetClipboardData")
	clipRegister = clipUser32.NewProc("RegisterClipboardFormatW")
	clipWindow   = clipUser32.NewProc("CreateWindowExW")
	clipDestroy  = clipUser32.NewProc("DestroyWindow")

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
// one thread, and another program may hold the clipboard for a moment. Without a
// window, others can open it at the same time, and Windows does not promise that
// writing works. The window is never shown and only lives as long as this: nobody
// answers its messages, and what was copied stays when it goes.
func withClipboard(ctx context.Context, fn func() error) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class, err := windows.UTF16PtrFromString("STATIC")
	if err != nil {
		return errCopy
	}
	const messageOnly = ^uintptr(2) // HWND_MESSAGE
	hwnd, _, _ := clipWindow.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, messageOnly, 0, 0, 0)
	if hwnd == 0 {
		return errCopy
	}
	defer clipDestroy.Call(hwnd)
	for {
		if ctx.Err() != nil {
			return errCopy
		}
		if ok, _, _ := clipOpen.Call(hwnd); ok != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return errCopy
		case <-time.After(5 * time.Millisecond):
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
	if n == 0 || n > 1<<20 {
		return nil
	}
	p, _, _ := clipLock.Call(h)
	if p == 0 {
		return nil
	}
	defer clipUnlock.Call(h)
	data := make([]byte, n)
	clipMove.Call(uintptr(unsafe.Pointer(&data[0])), p, n)
	return data
}

// upToZero cuts UTF-16 text after its end. The memory may be larger than asked for.
func upToZero(b []byte) []byte {
	for i := 0; i+1 < len(b); i += 2 {
		if b[i] == 0 && b[i+1] == 0 {
			return b[:i+2]
		}
	}
	return b
}

// setSecretClipboard keeps the text out of clipboard history (Win+V) and cloud
// sync. A random marker beside it identifies this copy when clearing.
func setSecretClipboard(ctx context.Context, text string) (clipToken, error) {
	units, err := windows.UTF16FromString(text)
	if err != nil {
		return clipToken{}, errCopy
	}
	value := make([]byte, 0, 2*len(units))
	for _, u := range units {
		value = binary.LittleEndian.AppendUint16(value, u)
	}
	marker := make([]byte, 8)
	rand.Read(marker)
	err = withClipboard(ctx, func() error {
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
	return clipToken{marker: binary.LittleEndian.Uint64(marker), digest: sha256.Sum256(value)}, err
}

func clearSecretClipboard(ctx context.Context, token clipToken) clearResult {
	result := clearRetryableError
	_ = withClipboard(ctx, func() error {
		format := clipFormat("OliverACCTS.Secret")
		if format == 0 {
			return errCopy
		}
		// What is there but cannot be read proves nothing. The sequence number
		// is no proof either: closing the clipboard raises it once more.
		var marker *uint64
		if ok, _, _ := clipHas.Call(format); ok != 0 {
			data := clipRead(format)
			if len(data) < 8 {
				return errCopy
			}
			n := binary.LittleEndian.Uint64(data)
			marker = &n
		}
		var text []byte
		if ok, _, _ := clipHas.Call(clipUnicodeText); ok != 0 {
			if text = clipRead(clipUnicodeText); text == nil {
				return errCopy
			}
			text = upToZero(text)
		}
		if token.secretOnClipboard(marker, text) == clearReplaced {
			result = clearReplaced
			return nil
		}
		if ctx.Err() == nil {
			if ok, _, _ := clipEmpty.Call(); ok != 0 {
				result = clearCleared
			}
		}
		return nil
	})
	return result
}
