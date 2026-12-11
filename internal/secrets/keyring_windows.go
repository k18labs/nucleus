//go:build windows

package secrets

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func verifyKeyringDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ErrInsecureKeyring
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ErrInsecureKeyring
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return ErrInsecureKeyring
	}
	defer windows.CloseHandle(h)
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return ErrInsecureKeyring
	}
	desc, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return ErrInsecureKeyring
	}
	owner, _, err := desc.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return ErrInsecureKeyring
	}
	dacl, _, err := desc.DACL()
	if err != nil || dacl == nil {
		return ErrInsecureKeyring
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return ErrInsecureKeyring
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return ErrInsecureKeyring
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return ErrInsecureKeyring
		}
	}
	return nil
}

func ensureKeyringDirectory(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrInsecureKeyring
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(path)
	if parent != path {
		if err := ensureKeyringDirectory(parent); err != nil {
			return err
		}
	}
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	userSID := tokenUser.User.Sid.String()
	desc, err := windows.SecurityDescriptorFromString("O:" + userSID + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + userSID + ")")
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: desc}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(name, &attrs); err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return err
	}
	return verifyKeyringDirectory(path)
}

func openKeyringRead(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_SEQUENTIAL_SCAN, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func verifyKeyringFile(file *os.File, _ os.FileInfo) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return ErrInsecureKeyring
	}
	desc, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return ErrInsecureKeyring
	}
	owner, _, err := desc.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return ErrInsecureKeyring
	}
	dacl, _, err := desc.DACL()
	if err != nil || dacl == nil {
		return ErrInsecureKeyring
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return ErrInsecureKeyring
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return ErrInsecureKeyring
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return ErrInsecureKeyring
		}
		if sid.Equals(user.User.Sid) && ace.Mask&windows.ACCESS_MASK(windows.GENERIC_ALL|windows.GENERIC_WRITE|windows.WRITE_DAC|windows.WRITE_OWNER) != 0 {
			continue
		}
		if sid.IsWellKnown(windows.WinLocalSystemSid) && ace.Mask&windows.ACCESS_MASK(windows.GENERIC_ALL|windows.GENERIC_WRITE|windows.WRITE_DAC|windows.WRITE_OWNER) != 0 {
			continue
		}
		return ErrInsecureKeyring
	}
	return nil
}

func createKeyringNew(path string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	desc, err := windows.SecurityDescriptorFromString("O:" + user.User.Sid.String() + "D:P(A;;FA;;;SY)(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: desc}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, windows.FILE_SHARE_DELETE, &attributes, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if err == windows.ERROR_FILE_EXISTS || err == windows.ERROR_ALREADY_EXISTS {
			return nil, os.ErrExist
		}
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func syncKeyringDirectory(_ string) error { return nil }

func replaceKeyringFile(temp, path string) error {
	from, err := windows.UTF16PtrFromString(temp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
