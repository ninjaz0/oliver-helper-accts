//go:build darwin && cgo

package appinstall

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework Security
#import <Foundation/Foundation.h>
#import <Security/Security.h>

#define ACCTS_OPENAI "anchor apple generic" \
	" and certificate 1[field.1.2.840.113635.100.6.2.6] exists" \
	" and certificate leaf[field.1.2.840.113635.100.6.1.13] exists" \
	" and certificate leaf[subject.OU] = \"2DC432GLL2\""

// acctsSigned checks an application, or a single program.
static int acctsSigned(const char *path, int application) {
	@autoreleasepool {
		CFStringRef rule = application ? CFSTR(ACCTS_OPENAI " and identifier \"com.openai.codex\"") : CFSTR(ACCTS_OPENAI);
		SecRequirementRef req = NULL;
		if (SecRequirementCreateWithString(rule, 0, &req) != errSecSuccess) return -1;
		NSURL *url = [NSURL fileURLWithFileSystemRepresentation:path isDirectory:application != 0 relativeToURL:nil];
		SecStaticCodeRef code = NULL;
		BOOL trusted = NO;
		if (SecStaticCodeCreateWithPath((__bridge CFURLRef)url, 0, &code) == errSecSuccess) {
			SecCSFlags flags = kSecCSCheckAllArchitectures | kSecCSCheckNestedCode | kSecCSStrictValidate;
			trusted = SecStaticCodeCheckValidity(code, flags, req) == errSecSuccess;
			CFRelease(code);
		}
		CFRelease(req);
		return trusted;
	}
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
	"unsafe"
)

func verify(ctx context.Context, app string) error {
	path := C.CString(app)
	defer C.free(unsafe.Pointer(path))
	switch C.acctsSigned(path, 1) {
	case -1:
		return errors.New("invalid signing requirement")
	case 0:
		return errBroken
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute) // it reads every file
	defer cancel()
	// The ticket comes with the application. If this cannot be confirmed, the image
	// stays: OpenAI has signed it, so another try may do.
	if err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "-R=notarized", app).Run(); err != nil {
		return fmt.Errorf("cannot confirm the notarization: %w", err)
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/spctl", "--assess", "--type", "execute", "--verbose=4", app).CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return assessment(exit.ExitCode(), string(out))
	}
	return err
}

// officialProgram checks a program or library of a release. OpenAI has signed them
// all, also the ones of others.
func officialProgram(_ context.Context, program, name string) error {
	path := C.CString(program)
	defer C.free(unsafe.Pointer(path))
	if C.acctsSigned(path, 0) != 1 {
		return fmt.Errorf("%w: %s is not signed by OpenAI", errBroken, name)
	}
	return nil
}
