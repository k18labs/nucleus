package backup

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

func mkdirPrivate(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("read backup directory owner: %w", err)
	}
	sid := user.User.Sid.String()
	descriptor, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return fmt.Errorf("build private backup ACL: %w", err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attributes := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	if err := windows.CreateDirectory(name, attributes); err != nil {
		return err
	}
	return nil
}

// DirectorySyncSupported reports whether this platform requests a directory
// metadata flush through a supported API. Windows does not expose a documented
// user-mode Win32 directory-handle flush contract, so backup operations cannot
// promise namespace durability across sudden power loss there.
func DirectorySyncSupported() bool { return false }

func syncDirectory(string) error { return nil }
