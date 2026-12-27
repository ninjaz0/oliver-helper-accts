//go:build darwin && cgo

package agent

/*
#cgo LDFLAGS: -framework CFNetwork -framework CoreFoundation
#include <string.h>
#include <CoreFoundation/CoreFoundation.h>
#include <CFNetwork/CFNetwork.h>

typedef struct {
	int ok, pac;
	int httpEnable, httpsEnable, socksEnable, excludeSimple;
	int httpPort, httpsPort, socksPort;
	char httpHost[256], httpsHost[256], socksHost[256];
	char exceptions[8192];
} acctsProxyInfo;

// Values from CFDictionaryGetValue / CFArrayGetValueAtIndex follow the Get
// rule (not owned) and are never released here.
static int acctsCopyCString(CFTypeRef v, char *buf, CFIndex size) {
	if (v == NULL || CFGetTypeID(v) != CFStringGetTypeID()) {
		return 0;
	}
	return CFStringGetCString((CFStringRef)v, buf, size, kCFStringEncodingUTF8) ? 1 : 0;
}

static int acctsInt(CFDictionaryRef d, CFStringRef key) {
	int out = 0;
	CFTypeRef v = CFDictionaryGetValue(d, key);
	if (v == NULL || CFGetTypeID(v) != CFNumberGetTypeID()) {
		return 0;
	}
	if (!CFNumberGetValue((CFNumberRef)v, kCFNumberIntType, &out)) {
		return 0;
	}
	return out;
}

static void acctsString(CFDictionaryRef d, CFStringRef key, char *buf, CFIndex size) {
	if (!acctsCopyCString(CFDictionaryGetValue(d, key), buf, size)) {
		buf[0] = '\0';
	}
}

static void acctsReadProxy(acctsProxyInfo *out) {
	memset(out, 0, sizeof(*out));
	// Copy rule: the dictionary is owned and released below.
	CFDictionaryRef d = CFNetworkCopySystemProxySettings();
	if (d == NULL) {
		return;
	}
	if (CFGetTypeID(d) != CFDictionaryGetTypeID()) {
		CFRelease(d);
		return;
	}
	out->ok = 1;
 out->pac = acctsInt(d, CFSTR("ProxyAutoConfigEnable")) || acctsInt(d, CFSTR("ProxyAutoDiscoveryEnable"));
	out->httpEnable = acctsInt(d, CFSTR("HTTPEnable"));
	out->httpPort = acctsInt(d, CFSTR("HTTPPort"));
	acctsString(d, CFSTR("HTTPProxy"), out->httpHost, (CFIndex)sizeof(out->httpHost));
	out->httpsEnable = acctsInt(d, CFSTR("HTTPSEnable"));
	out->httpsPort = acctsInt(d, CFSTR("HTTPSPort"));
	acctsString(d, CFSTR("HTTPSProxy"), out->httpsHost, (CFIndex)sizeof(out->httpsHost));
	out->socksEnable = acctsInt(d, CFSTR("SOCKSEnable"));
	out->socksPort = acctsInt(d, CFSTR("SOCKSPort"));
	acctsString(d, CFSTR("SOCKSProxy"), out->socksHost, (CFIndex)sizeof(out->socksHost));
	out->excludeSimple = acctsInt(d, CFSTR("ExcludeSimpleHostnames"));

	CFTypeRef list = CFDictionaryGetValue(d, CFSTR("ExceptionsList"));
	if (list != NULL && CFGetTypeID(list) == CFArrayGetTypeID()) {
		size_t used = 0;
		CFIndex n = CFArrayGetCount((CFArrayRef)list);
		for (CFIndex i = 0; i < n; i++) {
			char item[512];
			if (!acctsCopyCString(CFArrayGetValueAtIndex((CFArrayRef)list, i), item, (CFIndex)sizeof(item))) {
				continue;
			}
			size_t len = strlen(item);
			if (len == 0 || used + len + 2 > sizeof(out->exceptions)) {
				continue;
			}
			memcpy(out->exceptions + used, item, len);
			used += len;
			out->exceptions[used++] = '\n';
			out->exceptions[used] = '\0';
		}
	}
	CFRelease(d);
}
*/
import "C"

import "strings"

// readSystemProxy reads the manual proxies from macOS network settings through
// CFNetwork (no subprocess; see proc_audit_test.go).
func readSystemProxy() proxySettings {
	var info C.acctsProxyInfo
	C.acctsReadProxy(&info)
	if info.ok == 0 {
		return proxySettings{}
	}
	p := proxySettings{PAC: info.pac != 0, Disabled: info.pac == 0 && info.httpEnable == 0 && info.httpsEnable == 0 && info.socksEnable == 0}
	if info.httpEnable != 0 {
		p.HTTP = joinProxyHost(C.GoString(&info.httpHost[0]), int(info.httpPort))
	}
	if info.httpsEnable != 0 {
		p.HTTPS = joinProxyHost(C.GoString(&info.httpsHost[0]), int(info.httpsPort))
	}
	if info.socksEnable != 0 {
		p.SOCKS = joinProxyHost(C.GoString(&info.socksHost[0]), int(info.socksPort))
	}
	p.BypassLocal = info.excludeSimple != 0
	for _, e := range strings.Split(C.GoString(&info.exceptions[0]), "\n") {
		if e = strings.TrimSpace(e); e != "" {
			p.Bypass = append(p.Bypass, e)
		}
	}
	return p
}
