//go:build windows

package vault

import (
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// On Windows the vault directory and file carry a protected DACL whose only
// entry gives the current user full control.
func TestOwnerOnlyACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault")
	v, err := Create(dir, testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	assertOwnerOnly(t, dir)
	assertOwnerOnly(t, filepath.Join(dir, FileName))

	if err := v.Put(validHTTPEntry()); err != nil {
		t.Fatalf("Put: %v", err)
	}
	assertOwnerOnly(t, dir)
	assertOwnerOnly(t, filepath.Join(dir, FileName))
}

func assertOwnerOnly(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read security of %s: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("security control of %s: %v", path, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s: DACL is not protected; it inherits from the parent", path)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("%s: no DACL (%v)", path, err)
	}
	if dacl.AceCount != 1 {
		t.Fatalf("%s: DACL has %d entries, want 1", path, dacl.AceCount)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatalf("%s: read ACE: %v", path, err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
		t.Fatalf("%s: ACE type = %d, want access allowed", path, ace.Header.AceType)
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.Equals(user.User.Sid) {
		t.Fatalf("%s: ACE is for %s, want the current user %s", path, sid, user.User.Sid)
	}
	const fullControl = 0x1F01FF // FILE_ALL_ACCESS
	if ace.Mask != fullControl {
		t.Fatalf("%s: ACE mask = %#x, want full control", path, ace.Mask)
	}
}
