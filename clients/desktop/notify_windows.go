package main

import (
	"runtime"
	"syscall"
	"unsafe"

	"github.com/go-ole/go-ole"
	"golang.org/x/sys/windows"
)

// newNotifier wraps the Wails notifications service (WinRT toast). Windows needs no
// runtime consent prompt; failures to register the toast activator disable it.
func newNotifier(b notifyBackend) notifier {
	// Wails exposes only authorization stubs on Windows.
	b.Check, b.Authorize = nil, nil
	return &backendNotifier{b: b, channelStatus: toastStatus}
}

func toastStatus() string {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	com := windows.NewLazySystemDLL("combase.dll")
	init, uninit := com.NewProc("RoInitialize"), com.NewProc("RoUninitialize")
	if init.Find() != nil || uninit.Find() != nil {
		return "unknown"
	}
	hr, _, _ := init.Call(1)
	if int32(hr) < 0 {
		return "unknown"
	}
	defer uninit.Call()
	factory, err := ole.RoGetActivationFactory("Windows.UI.Notifications.ToastNotificationManager",
		ole.NewGUID("50ac103f-d235-4598-bbef-98fe4d1a3ad4"))
	if err != nil || factory == nil {
		return "unknown"
	}
	defer factory.Release()
	name, err := ole.NewHString(appName)
	if err != nil {
		return "unknown"
	}
	defer ole.DeleteHString(name)
	type managerTable struct {
		ole.IInspectableVtbl
		CreateToastNotifier, CreateToastNotifierWithID uintptr
	}
	type notifierTable struct {
		ole.IInspectableVtbl
		Show, Hide, GetSetting uintptr
	}
	manager := (*managerTable)(unsafe.Pointer(factory.RawVTable))
	var notifier *ole.IInspectable
	hr, _, _ = syscall.SyscallN(manager.CreateToastNotifierWithID, uintptr(unsafe.Pointer(factory)), uintptr(name), uintptr(unsafe.Pointer(&notifier)))
	if int32(hr) < 0 || notifier == nil {
		return "unknown"
	}
	defer notifier.Release()
	table := (*notifierTable)(unsafe.Pointer(notifier.RawVTable))
	var setting int32
	hr, _, _ = syscall.SyscallN(table.GetSetting, uintptr(unsafe.Pointer(notifier)), uintptr(unsafe.Pointer(&setting)))
	if int32(hr) < 0 {
		return "unknown"
	}
	switch setting {
	case 0:
		return "authorized"
	case 1, 2, 3:
		return "disabled"
	case 4:
		return "unavailable"
	}
	return "unknown"
}
