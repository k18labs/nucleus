package bootstrap

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func createPrivateTokenFile(parent string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read bootstrap file owner identity: %w", err)
	}
	sid := user.User.Sid.String()
	// Assign a protected DACL at creation, before the file contains any secret.
	desc, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;SY)(A;;FA;;;" + sid + ")")
	if err != nil {
		return nil, fmt.Errorf("build private bootstrap file security descriptor: %w", err)
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: desc}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	for range 10 {
		path := filepath.Join(parent, ".bootstrap-token-"+rand.Text())
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return nil, err
		}
		handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, windows.FILE_SHARE_DELETE, &attributes, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(handle), path), nil
	}
	return nil, fmt.Errorf("unable to reserve a private bootstrap file name")
}

func verifyPrivateTokenFile(file *os.File, _ os.FileInfo) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("read bootstrap file owner identity: %w", err)
	}
	desc, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("%w: inspect Windows file security: %v", ErrInsecureTokenFile, err)
	}
	owner, _, err := desc.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return ErrInsecureTokenFile
	}
	dacl, _, err := desc.DACL()
	if err != nil || dacl == nil {
		return ErrInsecureTokenFile
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return ErrInsecureTokenFile
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return ErrInsecureTokenFile
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return ErrInsecureTokenFile
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return ErrInsecureTokenFile
		}
	}
	return nil
}
