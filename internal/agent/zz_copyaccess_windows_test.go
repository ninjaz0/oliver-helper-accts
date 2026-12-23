package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Diagnosis only, never to be merged: what three ways to copy a DACL leave.
func TestZZCopyAccess(t *testing.T) {
	const info = windows.DACL_SECURITY_INFORMATION
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal("unknown user")
	}
	set := func(path, sddl string, flags windows.SECURITY_INFORMATION) error {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			return err
		}
		acl, _, err := sd.DACL()
		if err != nil {
			return err
		}
		return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info|flags, nil, nil, acl, nil)
	}
	raw := func(from, to string, request bool) error {
		sd, err := windows.GetNamedSecurityInfo(from, windows.SE_FILE_OBJECT, info)
		if err != nil {
			return err
		}
		control, _, err := sd.Control()
		if err != nil {
			return err
		}
		if request && control&windows.SE_DACL_AUTO_INHERITED != 0 {
			if err := sd.SetControl(windows.SE_DACL_AUTO_INHERIT_REQ, windows.SE_DACL_AUTO_INHERIT_REQ); err != nil {
				return err
			}
		}
		flags := windows.SECURITY_INFORMATION(info | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
		if control&windows.SE_DACL_PROTECTED != 0 {
			flags = info | windows.PROTECTED_DACL_SECURITY_INFORMATION
		}
		name, err := windows.UTF16PtrFromString(to)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(name, windows.WRITE_DAC|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			return err
		}
		return errors.Join(windows.SetKernelObjectSecurity(h, flags, sd), windows.CloseHandle(h))
	}
	me := user.User.Sid.String()
	for kind, prepare := range map[string]func(string) error{
		"inherited": func(string) error { return nil },
		"protected": func(p string) error {
			return set(p, "D:P(A;;FA;;;"+me+")(A;;FR;;;BU)", windows.PROTECTED_DACL_SECURITY_INFORMATION)
		},
		"inherited and own":   func(p string) error { return set(p, "D:(A;;FR;;;BU)", windows.UNPROTECTED_DACL_SECURITY_INFORMATION) },
		"own, not protected ": func(p string) error { return raw(p, p, false) },
	} {
		dir := t.TempDir()
		from := filepath.Join(dir, "config.toml")
		if err := errors.Join(os.WriteFile(from, nil, 0600), prepare(from)); err != nil {
			t.Error(kind, "not prepared")
			continue
		}
		t.Logf("%s: original  %s   parent %s", kind, accessOf(from), accessOf(dir))
		for way, copyWay := range map[string]func(string, string) error{
			"now":              copyAccess,
			"raw":              func(a, b string) error { return raw(a, b, false) },
			"raw with request": func(a, b string) error { return raw(a, b, true) },
		} {
			to := filepath.Join(dir, "copy")
			err := errors.Join(os.WriteFile(to, nil, 0600), hardenPrivatePath(to, false), copyWay(from, to))
			got := accessOf(to)
			moved := filepath.Join(dir, "moved")
			err = errors.Join(err, os.Rename(to, moved))
			var code windows.Errno
			errors.As(err, &code)
			t.Logf("%s: %-16s same=%v after rename same=%v failed=%v (%d)\n    %s", kind, way, got == accessOf(from), accessOf(moved) == accessOf(from), err != nil, uint32(code), got)
			_ = os.Remove(moved)
		}
	}
}
