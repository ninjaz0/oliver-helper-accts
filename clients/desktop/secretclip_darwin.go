//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>
#include <stdlib.h>

static NSPasteboard *acctsPasteboard(const char *name) {
	return name ? [NSPasteboard pasteboardWithName:[NSString stringWithUTF8String:name]] : [NSPasteboard generalPasteboard];
}

// Keeps the text on this Mac (no Universal Clipboard) and marks it for
// clipboard managers that honour nspasteboard.org. Returns -1 on failure.
static long acctsSetSecret(const char *name, const char *text) {
	@autoreleasepool {
		NSPasteboard *board = acctsPasteboard(name);
		NSString *value = [NSString stringWithUTF8String:text];
		if (board == nil || value == nil) return -1;
		[board prepareForNewContentsWithOptions:NSPasteboardContentsCurrentHostOnly];
		if (![board setString:value forType:NSPasteboardTypeString]) return -1;
		[board setString:@"" forType:@"org.nspasteboard.ConcealedType"];
		return (long)board.changeCount;
	}
}

static long acctsPasteboardChanges(const char *name) {
	@autoreleasepool { return (long)acctsPasteboard(name).changeCount; }
}

static void acctsClearSecret(const char *name, long count) {
	@autoreleasepool {
		NSPasteboard *board = acctsPasteboard(name);
		if (board.changeCount == count) [board clearContents];
	}
}
*/
import "C"

import "unsafe"

func setSecretClipboard(text string) (uint64, error) { return setSecretPasteboard("", text) }
func clearSecretClipboard(token uint64)              { clearSecretPasteboard("", token) }

// name is empty for the general pasteboard; tests use a private one.
func setSecretPasteboard(name, text string) (uint64, error) {
	board, free := pasteboardName(name)
	defer free()
	value := C.CString(text)
	defer C.free(unsafe.Pointer(value))
	count := C.acctsSetSecret(board, value)
	if count < 0 {
		return 0, errCopy
	}
	return uint64(count), nil
}

func clearSecretPasteboard(name string, token uint64) {
	board, free := pasteboardName(name)
	defer free()
	C.acctsClearSecret(board, C.long(token))
}

func pasteboardChanges(name string) uint64 {
	board, free := pasteboardName(name)
	defer free()
	return uint64(C.acctsPasteboardChanges(board))
}

func pasteboardName(name string) (*C.char, func()) {
	if name == "" {
		return nil, func() {}
	}
	s := C.CString(name)
	return s, func() { C.free(unsafe.Pointer(s)) }
}
