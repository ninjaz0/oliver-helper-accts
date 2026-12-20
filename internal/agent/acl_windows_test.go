//go:build windows

package agent

import (
	"os"
	"path/filepath"
	"testing"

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
	path := filepath.Join(dir, "device.pem")
	if _, _, err := LoadOrCreateIdentity(path, true); err != nil {
		t.Fatal(err)
	}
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
		if InspectIdentity(path).PermOK {
			t.Errorf("accepted access for %s", other)
		}
		if _, _, err := LoadOrCreateIdentity(path, false); err == nil {
			t.Errorf("loaded broad identity for %s", other)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReplaceIdentityPEM(path, raw); err != nil {
		t.Fatal(err)
	}
	if info := InspectIdentity(path); !info.PermOK || info.Error != "" {
		t.Fatalf("replacement inherited broad DACL: %+v", info)
	}
}
