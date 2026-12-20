//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>

static void acctsRunOnMain(void (^block)(void)) {
	if ([NSThread isMainThread]) {
		block();
	} else {
		dispatch_sync(dispatch_get_main_queue(), block);
	}
}

static int acctsReduceTransparency(void) {
	__block BOOL reduce = NO;
	acctsRunOnMain(^{
		reduce = [[NSWorkspace sharedWorkspace] accessibilityDisplayShouldReduceTransparency];
	});
	return reduce ? 1 : 0;
}

// mode: 0 = follow system (nil), 1 = Aqua, 2 = DarkAqua.
static void acctsSetAppAppearance(int mode) {
	dispatch_async(dispatch_get_main_queue(), ^{
		NSAppearance *appearance = nil;
		if (mode == 1) {
			appearance = [NSAppearance appearanceNamed:NSAppearanceNameAqua];
		} else if (mode == 2) {
			appearance = [NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
		}
		[NSApp setAppearance:appearance];
	});
}

// Resize keeping the window's top edge fixed (Cocoa frames grow from the bottom-left).
static void acctsResizeKeepTop(void *handle, int width, int height) {
	NSWindow *window = (__bridge NSWindow *)handle;
	acctsRunOnMain(^{
		NSRect frame = window.frame;
		CGFloat top = NSMaxY(frame);
		frame.size.width = width;
		frame.size.height = height;
		frame.origin.y = top - height;
		[window setFrame:frame display:YES animate:NO];
	});
}
*/
import "C"

import "unsafe"

func reduceTransparency() bool { return C.acctsReduceTransparency() != 0 }

func setAppAppearance(mode int) { C.acctsSetAppAppearance(C.int(mode)) }

func nativeResizeKeepTop(handle unsafe.Pointer, w, h int) bool {
	if handle == nil {
		return false
	}
	C.acctsResizeKeepTop(handle, C.int(w), C.int(h))
	return true
}
