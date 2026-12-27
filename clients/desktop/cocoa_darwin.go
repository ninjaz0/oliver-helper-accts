//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework QuartzCore
#import <AppKit/AppKit.h>
#import <QuartzCore/QuartzCore.h>

static void acctsRunOnMain(void (^block)(void)) {
	if ([NSThread isMainThread]) {
		block();
	} else {
		dispatch_sync(dispatch_get_main_queue(), block);
	}
}

static int acctsReduceMotion(void) {
	__block BOOL reduce = YES;
	acctsRunOnMain(^{
		reduce = [[NSWorkspace sharedWorkspace] accessibilityDisplayShouldReduceMotion];
	});
	return reduce ? 1 : 0;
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
		NSRect work = (window.screen ?: NSScreen.mainScreen).visibleFrame;
        frame.size.width = MIN(width, NSWidth(work));
        frame.size.height = MIN(height, NSHeight(work));
        frame.origin.x = MAX(NSMinX(work), MIN(frame.origin.x, NSMaxX(work)-frame.size.width));
        frame.origin.y = MAX(NSMinY(work), MIN(top, NSMaxY(work))-frame.size.height);
		[window setFrame:frame display:YES animate:NO];
		[window invalidateShadow];
	});
}

// Give a borderless window real rounded corners: a clear, non-opaque window (Wails
// paints BackgroundColour into the NSWindow, which fills the square corners), a
// content view clipped to a continuous-curve radius, and a shadow re-derived from
// that rounded alpha mask.
static void acctsRoundWindow(void *handle, double radius) {
	NSWindow *window = (__bridge NSWindow *)handle;
	acctsRunOnMain(^{
		[window setOpaque:NO];
		[window setBackgroundColor:[NSColor clearColor]];
		NSView *content = window.contentView;
		content.wantsLayer = YES;
		content.layer.cornerRadius = radius;
		if (@available(macOS 11.0, *)) {
			content.layer.cornerCurve = kCACornerCurveContinuous;
		}
		content.layer.masksToBounds = YES;
		// Behind-window vibrancy is composited by the window server and can ignore
		// the layer mask; give it a matching resizable rounded mask image.
		for (NSView *sub in content.subviews) {
			if (![sub isKindOfClass:[NSVisualEffectView class]]) {
				continue;
			}
			CGFloat edge = radius * 2 + 1;
			NSImage *mask = [NSImage imageWithSize:NSMakeSize(edge, edge)
			                               flipped:NO
			                        drawingHandler:^BOOL(NSRect rect) {
				[[NSColor blackColor] setFill];
				[[NSBezierPath bezierPathWithRoundedRect:rect xRadius:radius yRadius:radius] fill];
				return YES;
			}];
			mask.capInsets = NSEdgeInsetsMake(radius, radius, radius, radius);
			mask.resizingMode = NSImageResizingModeStretch;
			((NSVisualEffectView *)sub).maskImage = mask;
		}
		[window setHasShadow:YES];
		[window invalidateShadow];
	});
}
*/
import "C"

import "unsafe"

func reduceTrayMotion() bool   { return C.acctsReduceMotion() != 0 }
func reduceTransparency() bool { return C.acctsReduceTransparency() != 0 }

func setAppAppearance(mode int) { C.acctsSetAppAppearance(C.int(mode)) }

func nativeResizeKeepTop(handle unsafe.Pointer, w, h int) bool {
	if handle == nil {
		return false
	}
	C.acctsResizeKeepTop(handle, C.int(w), C.int(h))
	return true
}

func nativeRoundWindow(handle unsafe.Pointer, radius float64) {
	if handle == nil {
		return
	}
	C.acctsRoundWindow(handle, C.double(radius))
}
