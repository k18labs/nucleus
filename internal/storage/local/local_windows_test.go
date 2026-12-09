package local_test

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsStorageDACLsAreProtected(t *testing.T) {
	adapter, root := newAdapter(t)
	staged := stage(t, adapter, uploadA, "blob")
	assertPrivateDACL(t, filepath.Join(root, "staging", uploadA))
	commit(t, adapter, staged, blobA)
	for _, path := range []string{root, filepath.Join(root, "staging"), filepath.Join(root, "objects"), filepath.Join(root, "objects", blobA)} {
		assertPrivateDACL(t, path)
	}
}

func assertPrivateDACL(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	desc, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s DACL control = %#x, %v, want protected DACL", path, control, err)
	}
	owner, _, err := desc.Owner()
	if err != nil || owner == nil {
		t.Fatalf("%s owner = %v, %v", path, owner, err)
	}
	dacl, _, err := desc.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		t.Fatalf("%s has no DACL entries: %v", path, err)
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("%s DACL has unexpected ACE type %#x", path, ace.Header.AceType)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(owner) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			t.Fatalf("%s has an unexpected grant for %v", path, sid)
		}
	}
}
