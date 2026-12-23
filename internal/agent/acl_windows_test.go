//go:build windows

package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsPrivateDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "child")
	writeTestFile(t, child, "")
	if !isPrivateFilePermOK(child, nil) {
		t.Fatal("child did not inherit a private DACL")
	}
	path := filepath.Join(dir, "device-token")
	writeTestFile(t, path, "token")
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"WD", "BU", "AU", "SY", "BA"} {
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;" + other + ")")
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatal(err)
		}
		if isPrivateFilePermOK(path, nil) {
			t.Errorf("accepted access for %s", other)
		}
	}
	if err := atomicWriteFile(path, []byte("token"), 0600); err != nil {
		t.Fatal(err)
	}
	if !isPrivateFilePermOK(path, nil) {
		t.Fatal("the replacement inherited a broad DACL")
	}
}

// accessOf names who may do what with a file, and whether that follows the
// folder. Windows notes besides whether it worked that out by itself, which
// gives nobody any access. Logs are public, so this does not say who the user is.
func accessOf(path string) string {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "unreadable"
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "unknown user"
	}
	text := strings.ReplaceAll(sd.String(), user.User.Sid.String(), "me")
	text = regexp.MustCompile(`S-1-[0-9-]+`).ReplaceAllString(text, "other")
	_, dacl, _ := strings.Cut(text, "D:")
	flags, entries, _ := strings.Cut(dacl, "(")
	if strings.Contains(flags, "P") {
		return "protected (" + entries
	}
	return "inherits (" + entries
}

// widen lets others read a file.
func widen(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;BU)")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func isPrivateFilePermOK(path string, _ os.FileInfo) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	return err == nil && privateDACL(sd)
}

// Reject null DACLs (unrestricted), unknown ACE types and grants to any other SID.
func privateDACL(sd *windows.SECURITY_DESCRIPTOR) bool {
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	readable := false
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) {
			return false
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 && ace.Mask&windows.FILE_READ_DATA != 0 {
			readable = true
		}
	}
	return readable
}
