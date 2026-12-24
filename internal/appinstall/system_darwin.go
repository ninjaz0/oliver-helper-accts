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
