//go:build darwin && cgo

package appinstall

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework CFNetwork
#import <Foundation/Foundation.h>
#import <CFNetwork/CFNetwork.h>

static void acctsProxyList(void *result, CFArrayRef list, CFErrorRef error) {
	if (list) *(CFArrayRef *)result = CFRetain(list);
	CFRunLoopStop(CFRunLoopGetCurrent());
}

// acctsRunScript asks a proxy script. It gives up after ten seconds.
static NSArray *acctsRunScript(NSDictionary *proxy, NSURL *target) {
	CFArrayRef result = NULL;
	CFStreamClientContext context = {0, &result, NULL, NULL, NULL};
	NSURL *address = proxy[(__bridge NSString *)kCFProxyAutoConfigurationURLKey];
	NSString *script = proxy[(__bridge NSString *)kCFProxyAutoConfigurationJavaScriptKey];
	CFRunLoopSourceRef source = NULL;
	if (address) source = CFNetworkExecuteProxyAutoConfigurationURL((__bridge CFURLRef)address, (__bridge CFURLRef)target, acctsProxyList, &context);
	else if (script) source = CFNetworkExecuteProxyAutoConfigurationScript((__bridge CFStringRef)script, (__bridge CFURLRef)target, acctsProxyList, &context);
	if (!source) return nil;
	CFStringRef mode = CFSTR("com.oliver.accts.proxy");
	CFRunLoopAddSource(CFRunLoopGetCurrent(), source, mode);
	CFRunLoopRunInMode(mode, 10, false);
	CFRunLoopSourceInvalidate(source);
	CFRelease(source);
	return CFBridgingRelease(result);
}

// acctsProxy returns "kind\nhost\nport", or nothing for a direct connection.
static char *acctsProxy(const char *address) {
	@autoreleasepool {
		NSURL *target = [NSURL URLWithString:@(address)];
		NSDictionary *settings = CFBridgingRelease(CFNetworkCopySystemProxySettings());
		if (!target || !settings) return NULL;
		NSArray *list = CFBridgingRelease(CFNetworkCopyProxiesForURL((__bridge CFURLRef)target, (__bridge CFDictionaryRef)settings));
		NSDictionary *proxy = list.firstObject;
		NSString *kind = proxy[(__bridge NSString *)kCFProxyTypeKey];
		if ([kind isEqualToString:(__bridge NSString *)kCFProxyTypeAutoConfigurationURL] ||
			[kind isEqualToString:(__bridge NSString *)kCFProxyTypeAutoConfigurationJavaScript]) {
			proxy = acctsRunScript(proxy, target).firstObject;
			kind = proxy[(__bridge NSString *)kCFProxyTypeKey];
		}
		NSString *host = proxy[(__bridge NSString *)kCFProxyHostNameKey], *scheme = nil;
		if ([kind isEqualToString:(__bridge NSString *)kCFProxyTypeHTTP] || [kind isEqualToString:(__bridge NSString *)kCFProxyTypeHTTPS]) scheme = @"http";
		if ([kind isEqualToString:(__bridge NSString *)kCFProxyTypeSOCKS]) scheme = @"socks5";
		if (!scheme || !host.length) return NULL;
		NSNumber *port = proxy[(__bridge NSString *)kCFProxyPortNumberKey];
		return strdup([NSString stringWithFormat:@"%@\n%@\n%@", scheme, host, port ?: @""].UTF8String);
	}
}
*/
import "C"

import (
	"strings"
	"unsafe"
)

func systemProxy(address string) (kind, host, port string) {
	a := C.CString(address)
	defer C.free(unsafe.Pointer(a))
	got := C.acctsProxy(a)
	if got == nil {
		return "", "", ""
	}
	defer C.free(unsafe.Pointer(got))
	if parts := strings.Split(C.GoString(got), "\n"); len(parts) == 3 {
		return parts[0], parts[1], parts[2]
	}
	return "", "", ""
}
