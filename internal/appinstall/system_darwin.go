//go:build darwin && cgo

package appinstall

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>

// acctsBundles lists the folders of an application that LaunchServices knows,
// one per line.
static char *acctsBundles(const char *identifier) {
	@autoreleasepool {
		NSMutableArray<NSString *> *paths = [NSMutableArray array];
		for (NSURL *url in [[NSWorkspace sharedWorkspace] URLsForApplicationsWithBundleIdentifier:@(identifier)])
			if (url.isFileURL && url.path.length) [paths addObject:url.path];
		return strdup([paths componentsJoinedByString:@"\n"].UTF8String ?: "");
	}
}

// acctsBundleInfo returns "identifier\nname\nversion". It reads the file each time,
// unlike NSBundle, and every kind of property list.
static char *acctsBundleInfo(const char *path) {
	@autoreleasepool {
		NSURL *url = [NSURL fileURLWithFileSystemRepresentation:path isDirectory:YES relativeToURL:nil];
		NSDictionary *info = CFBridgingRelease(CFBundleCopyInfoDictionaryInDirectory((__bridge CFURLRef)url));
		NSString *(^text)(NSString *, NSString *) = ^NSString *(NSString *key, NSString *other) {
			for (NSString *k in @[key, other]) {
				id v = info[k];
				if ([v isKindOfClass:[NSString class]] && [v length]) return [v stringByReplacingOccurrencesOfString:@"\n" withString:@" "];
			}
			return @"";
		};
		return strdup([NSString stringWithFormat:@"%@\n%@\n%@", text(@"CFBundleIdentifier", @"CFBundleIdentifier"),
			text(@"CFBundleDisplayName", @"CFBundleName"), text(@"CFBundleShortVersionString", @"CFBundleVersion")].UTF8String);
	}
}
*/
import "C"

import (
	"strings"
	"unsafe"
)

func systemBundles() []string {
	id := C.CString(BundleID)
	defer C.free(unsafe.Pointer(id))
	list := C.acctsBundles(id)
	defer C.free(unsafe.Pointer(list))
	return strings.FieldsFunc(C.GoString(list), func(r rune) bool { return r == '\n' })
}

func readBundle(app string) bundle {
	p := C.CString(app)
	defer C.free(unsafe.Pointer(p))
	got := C.acctsBundleInfo(p)
	defer C.free(unsafe.Pointer(got))
	parts := strings.Split(C.GoString(got), "\n")
	return bundle{parts[0], parts[1], parts[2]}
}
