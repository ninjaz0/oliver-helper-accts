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
static long acctsSetSecret(const char *name, const char *text, uint64_t marker) {
	@autoreleasepool {
		NSPasteboard *board = acctsPasteboard(name);
		NSString *value = [NSString stringWithUTF8String:text];
		if (board == nil || value == nil) return -1;
        NSPasteboardItem *item = [NSPasteboardItem new];
        if (![item setString:value forType:NSPasteboardTypeString] ||
            ![item setString:@"" forType:@"org.nspasteboard.ConcealedType"] ||
            ![item setData:[NSData dataWithBytes:&marker length:sizeof(marker)] forType:@"com.oliver.accts.secret"]) return -1;
        @try {
            [board prepareForNewContentsWithOptions:NSPasteboardContentsCurrentHostOnly];
            if (![board writeObjects:@[item]]) return -1;
            return (long)board.changeCount;
        } @catch (NSException *e) { return -1; }
    }
}

static long acctsPasteboardChanges(const char *name) {
	@autoreleasepool { return (long)acctsPasteboard(name).changeCount; }
}

static int acctsClearSecret(const char *name, long count, uint64_t marker) {
 @autoreleasepool {
  @try {
   NSPasteboard *board = acctsPasteboard(name);
   if (!board || board.changeCount < 0) return 0;
   if (board.changeCount != count) return 2;
   NSData *data = [board dataForType:@"com.oliver.accts.secret"];
   if (data.length != sizeof(marker)) return 0;
   if (memcmp(data.bytes, &marker, sizeof(marker)) || board.changeCount != count) return 2;
   return [board clearContents] > count ? 1 : 0;
  } @catch (NSException *e) { return 0; }
 }
}
*/
import "C"

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"unsafe"
)

func setSecretClipboard(ctx context.Context, text string) (clipToken, error) {
	if ctx.Err() != nil {
		return clipToken{}, errCopy
	}
	return setSecretPasteboard("", text)
}
func clearSecretClipboard(ctx context.Context, token clipToken) clearResult {
	if ctx.Err() != nil {
		return clearRetryableError
	}
	return clearSecretPasteboard("", token)
}

func setSecretPasteboard(name, text string) (clipToken, error) {
	board, free := pasteboardName(name)
	defer free()
	value := C.CString(text)
	defer C.free(unsafe.Pointer(value))
	var buf [8]byte
	rand.Read(buf[:])
	marker := binary.LittleEndian.Uint64(buf[:])
	count := C.acctsSetSecret(board, value, C.uint64_t(marker))
	if count < 0 {
		return clipToken{}, errCopy
	}
	return clipToken{marker: marker, changes: uint64(count)}, nil
}

func clearSecretPasteboard(name string, token clipToken) clearResult {
	board, free := pasteboardName(name)
	defer free()
	return clearResult(C.acctsClearSecret(board, C.long(token.changes), C.uint64_t(token.marker)))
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
