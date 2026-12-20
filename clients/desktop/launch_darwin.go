//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>

// Four-char Apple event codes, spelled out so we do not depend on which
// umbrella header exports AERegistry constants.
#define ACCTS_FCC(a, b, c, d) ((OSType)(((a) << 24) | ((b) << 16) | ((c) << 8) | (d)))

static void acctsLaunchRunOnMain(void (^block)(void)) {
	if ([NSThread isMainThread]) {
		block();
	} else {
		dispatch_sync(dispatch_get_main_queue(), block);
	}
}

// 0 = not yet known, 1 = opened by the user, 2 = launched by the system at login.
static int acctsLaunchState = 0;
static id acctsLaunchObserver = nil;

// The 'oapp' Apple event that finishes launching says why we were started:
// keyAEPropData == keyAELaunchedAsLogInItem ('lgit') for login items
// (SMAppService.mainApp and the legacy Login Items list), 'svit' for service
// items. It is only current while NSApplicationDidFinishLaunching is posted, so
// the observer must be registered before [NSApp run].
static void acctsWatchLaunch(void) {
	if (acctsLaunchObserver != nil) {
		return;
	}
	acctsLaunchObserver = [[NSNotificationCenter defaultCenter]
		addObserverForName:NSApplicationDidFinishLaunchingNotification
		            object:nil
		             queue:nil
		        usingBlock:^(NSNotification *note) {
			int state = 1;
			NSAppleEventDescriptor *ev = [[NSAppleEventManager sharedAppleEventManager] currentAppleEvent];
			if (ev != nil && ev.eventClass == ACCTS_FCC('a', 'e', 'v', 't') &&
			    ev.eventID == ACCTS_FCC('o', 'a', 'p', 'p')) {
				OSType why = [ev paramDescriptorForKeyword:ACCTS_FCC('p', 'r', 'd', 't')].enumCodeValue;
				if (why == ACCTS_FCC('l', 'g', 'i', 't') || why == ACCTS_FCC('s', 'v', 'i', 't')) {
					state = 2;
				}
			}
			acctsLaunchState = state;
			if (acctsLaunchObserver != nil) {
				[[NSNotificationCenter defaultCenter] removeObserver:acctsLaunchObserver];
				acctsLaunchObserver = nil;
			}
		}];
}

// Read on the main thread: a dispatch_sync waits until AppKit has finished
// posting NSApplicationDidFinishLaunching to every observer.
static int acctsLaunchKind(void) {
	__block int state = 0;
	acctsLaunchRunOnMain(^{
		state = acctsLaunchState;
	});
	return state;
}

// Places a window of width x height points at the top-right corner of the
// visible frame (below the menu bar) of the screen under the mouse, `right`
// points from the right edge and `top` points below the menu bar. That spot is
// visible even when the status item is hidden behind the notch or a menu bar
// manager.
static int acctsPlaceTopRight(void *handle, int width, int height, int top, int right) {
	if (handle == NULL) {
		return 0;
	}
	NSWindow *window = (__bridge NSWindow *)handle;
	__block int ok = 0;
	acctsLaunchRunOnMain(^{
		NSPoint mouse = [NSEvent mouseLocation];
		NSScreen *screen = nil;
		for (NSScreen *s in [NSScreen screens]) {
			if (NSMouseInRect(mouse, s.frame, NO)) {
				screen = s;
				break;
			}
		}
		if (screen == nil) {
			screen = [NSScreen mainScreen];
		}
		if (screen == nil) {
			screen = [[NSScreen screens] firstObject];
		}
		if (screen == nil) {
			return;
		}
		NSRect vis = screen.visibleFrame;
		CGFloat w = MIN((CGFloat)width, vis.size.width);
		CGFloat h = MIN((CGFloat)height, vis.size.height);
		CGFloat x = MAX(NSMaxX(vis) - w - right, NSMinX(vis));
		CGFloat y = MAX(NSMaxY(vis) - top - h, NSMinY(vis));
		[window setFrame:NSMakeRect(x, y, w, h) display:YES animate:NO];
		ok = 1;
	});
	return ok;
}
*/
import "C"

import "unsafe"

// watchLaunchEvent must run before application.Run so the observer sees
// NSApplicationDidFinishLaunching.
func watchLaunchEvent() { C.acctsWatchLaunch() }

// launchedAtLogin reports whether macOS started this process as a login item.
func launchedAtLogin() bool { return C.acctsLaunchKind() == 2 }

// placeLaunchPopover puts the popover at the top-right of the screen under the
// mouse; the tray anchor is not used because the status item may be hidden.
func placeLaunchPopover(handle unsafe.Pointer, w, h int) bool {
	return C.acctsPlaceTopRight(handle, C.int(w), C.int(h), C.int(trayWindowOffset), C.int(popoverMargin)) != 0
}
