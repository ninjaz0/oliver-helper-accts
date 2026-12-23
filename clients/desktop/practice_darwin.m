//go:build darwin && cgo && practice

#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>
#include "practice_darwin.h"

void acctsPracticeRun(void) {
	[NSApplication sharedApplication];
	[NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
	[NSApp run];
}

void acctsPracticeStop(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		[NSApp stop:nil];
		[NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined location:NSZeroPoint modifierFlags:0 timestamp:0 windowNumber:0 context:nil subtype:0 data1:0 data2:0] atStart:YES];
	});
}

static BOOL save(NSBitmapImageRep *rep, NSString *path) {
	return [[rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}] writeToFile:path atomically:YES];
}

// Two pictures, because a view cannot draw the web page inside it.
int acctsPracticeShot(void *window, const char *name) {
	id s = (__bridge id)window;
	NSString *base = @(name);
	dispatch_semaphore_t done = dispatch_semaphore_create(0);
	__block int ok = 0;
	dispatch_async(dispatch_get_main_queue(), ^{
		NSWindow *w = [s valueForKey:@"window"];
		WKWebView *web = [s valueForKey:@"web"];
		NSView *frame = w.contentView.superview;
		if (frame == nil || web == nil) {
			dispatch_semaphore_signal(done);
			return;
		}
		NSBitmapImageRep *rep = [frame bitmapImageRepForCachingDisplayInRect:frame.bounds];
		[frame cacheDisplayInRect:frame.bounds toBitmapImageRep:rep];
		BOOL first = save(rep, [base stringByAppendingString:@"-window.png"]);
		[web takeSnapshotWithConfiguration:nil
		                 completionHandler:^(NSImage *image, NSError *error) {
			                 NSBitmapImageRep *page = image != nil ? [NSBitmapImageRep imageRepWithData:image.TIFFRepresentation] : nil;
			                 ok = first && page != nil && save(page, [base stringByAppendingString:@"-page.png"]);
			                 dispatch_semaphore_signal(done);
		                 }];
	});
	dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC));
	return ok;
}
