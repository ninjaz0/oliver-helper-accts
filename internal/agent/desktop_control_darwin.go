//go:build darwin && cgo

package agent

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework Security
#import <AppKit/AppKit.h>
#import <Security/Security.h>
#include <libproc.h>
#include <unistd.h>

typedef struct {
	int pid;
	uint64_t started;
	char path[PROC_PIDPATHINFO_MAXSIZE];
} ACCTSDesktop;

// Query LaunchServices in the current GUI session. The CLI, IDE extensions
// and ChatGPT Classic do not own this bundle identifier.
static int desktopInfo(NSRunningApplication *app, ACCTSDesktop *d) {
	struct proc_bsdinfo info;
	int pid = app.processIdentifier;
	if (pid <= 0 || proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, sizeof(info)) != sizeof(info) || info.pbi_uid != getuid()) return 0;
	NSString *exe = app.executableURL.lastPathComponent;
	if (![app.bundleIdentifier isEqualToString:@"com.openai.codex"] ||
		(![exe isEqualToString:@"ChatGPT"] && ![exe isEqualToString:@"Codex"])) return 0;
	d->pid = pid;
	d->started = info.pbi_start_tvsec * 1000000ULL + info.pbi_start_tvusec;
	return [app.bundleURL getFileSystemRepresentation:d->path maxLength:sizeof(d->path)];
}
static int desktopList(ACCTSDesktop *dest, int cap) {
	@autoreleasepool {
		int n = 0;
		for (NSRunningApplication *app in [NSRunningApplication runningApplicationsWithBundleIdentifier:@"com.openai.codex"]) {
			if (n == cap) return -1;
			if (desktopInfo(app, &dest[n])) n++;
		}
		return n;
	}
}
static int desktopTrusted(const char *path, int pid) {
	@autoreleasepool {
		SecRequirementRef req = NULL;
		CFStringRef rule = CFSTR("anchor apple generic and certificate leaf[subject.OU] = \"2DC432GLL2\" and identifier \"com.openai.codex\"");
		if (SecRequirementCreateWithString(rule, 0, &req) != errSecSuccess) return 0;
		BOOL trusted = NO;
		if (pid > 0) {
			SecCodeRef code = NULL;
			NSDictionary *guest = @{(__bridge NSString *)kSecGuestAttributePid: @(pid)};
			if (!SecCodeCopyGuestWithAttributes(NULL, (__bridge CFDictionaryRef)guest, 0, &code)) {
				trusted = SecCodeCheckValidity(code, 0, req) == errSecSuccess;
				CFRelease(code);
			}
		} else {
			SecStaticCodeRef code = NULL;
			NSURL *url = [NSURL fileURLWithFileSystemRepresentation:path isDirectory:YES relativeToURL:nil];
			if (!SecStaticCodeCreateWithPath((__bridge CFURLRef)url, 0, &code)) {
				trusted = SecStaticCodeCheckValidity(code, 0, req) == errSecSuccess;
				CFRelease(code);
			}
		}
		CFRelease(req);
		return trusted;
	}
}
static int desktopQuit(ACCTSDesktop original) {
	@autoreleasepool {
		NSRunningApplication *app = [NSRunningApplication runningApplicationWithProcessIdentifier:original.pid];
		ACCTSDesktop current = {0};
		if (!app || app.terminated) return 0;
		if (!desktopInfo(app, &current) || current.started != original.started ||
			strcmp(current.path, original.path) || !desktopTrusted(original.path, original.pid)) return -1;
		return [app terminate] ? 1 : -1;
	}
}
*/
import "C"

import (
	"context"
	"errors"
	"time"
	"unsafe"
)

func isPlatformDesktopAppRunning() bool {
	var apps [1]C.ACCTSDesktop
	return C.desktopList(&apps[0], 1) != 0
}

// macDesktopController only manages desktop apps in the current login session.
type macDesktopController struct {
	GracefulTimeout time.Duration
}

func newPlatformDesktopController() DesktopController {
	// ChatGPT can take several seconds to quit even when idle. If it quits
	// after we gave up, it stays closed like one that its user has closed.
	return &macDesktopController{GracefulTimeout: 15 * time.Second}
}

func (*macDesktopController) Starting() (left time.Duration) {
	var entries [16]C.ACCTSDesktop
	n := max(0, int(C.desktopList(&entries[0], C.int(len(entries)))))
	for _, app := range entries[:n] {
		left = max(left, stillStarting(time.UnixMicro(int64(app.started))))
	}
	return left
}

func (c *macDesktopController) StopRunning(bool) ([]DesktopApp, error) {
	var entries [16]C.ACCTSDesktop
	n := int(C.desktopList(&entries[0], C.int(len(entries))))
	if n < 0 {
		return nil, errDesktopBusy
	}
	defer invalidateDesktopRunningCache()
	var stopped []DesktopApp
	// A successful quit request does not prove that the application exited.
	// Never reopen an instance that refused, or which the user closes later.
	actuallyStopped := func() []DesktopApp {
		var closed []DesktopApp
		for _, app := range stopped {
			live := false
			for _, pid := range app.PIDs {
				if processAlive(pid) {
					live = true
				}
			}
			if !live {
				closed = append(closed, app)
			}
		}
		return closed
	}
	for _, app := range entries[:n] {
		switch C.desktopQuit(app) {
		case -1:
			return actuallyStopped(), errDesktopBusy
		case 1:
			stopped = mergeDesktopApps(stopped, []DesktopApp{{Name: "ChatGPT", Path: C.GoString(&app.path[0]), PIDs: []int{int(app.pid)}}})
		}
	}
	end := time.Now().Add(c.GracefulTimeout)
	// LaunchServices can remove an app before its process finishes flushing
	// files. Both the bundle list and the original processes must be gone.
	for isPlatformDesktopAppRunning() || len(actuallyStopped()) != len(stopped) {
		if !time.Now().Before(end) {
			return actuallyStopped(), errDesktopBusy
		}
		time.Sleep(80 * time.Millisecond)
	}
	return stopped, nil
}

func (*macDesktopController) Relaunch(apps []DesktopApp) error {
	defer invalidateDesktopRunningCache()
	var errs []error
	for _, app := range apps {
		p := C.CString(app.Path)
		trusted := C.desktopTrusted(p, 0) != 0
		C.free(unsafe.Pointer(p))
		if !trusted {
			errs = append(errs, errors.New("无法核实原应用签名"))
			continue
		}
		var live [16]C.ACCTSDesktop
		n := int(C.desktopList(&live[0], C.int(len(live))))
		if n < 0 {
			return errDesktopBusy
		}
		alreadyOpen := false
		for _, d := range live[:n] {
			if C.GoString(&d.path[0]) == app.Path {
				alreadyOpen = true
				break
			}
		}
		if alreadyOpen {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		err := newHiddenCommand(ctx, "/usr/bin/open", app.Path).Run()
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
