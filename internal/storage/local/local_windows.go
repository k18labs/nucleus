package local

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/k18labs/nucleus/internal/storage"
)

func checkPlatform(path string) error {
	drive := filepath.VolumeName(path)
	if len(drive) != 2 || drive[1] != ':' {
		return fmt.Errorf("%w: local storage requires a local drive", storage.ErrInvalid)
	}
	root, err := windows.UTF16PtrFromString(drive + string(filepath.Separator))
	if err != nil {
		return err
	}
	if windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return fmt.Errorf("%w: local storage requires a local fixed drive", storage.ErrInvalid)
	}
	return nil
}

func checkFilesystem(staging, objects directory) error {
	var dirs [2]windows.ByHandleFileInformation
	for i, dir := range []directory{staging, objects} {
		handle := windows.Handle(dir.file.Fd())
		if err := windows.GetFileInformationByHandle(handle, &dirs[i]); err != nil {
			return err
		}
		var filesystem [16]uint16
		err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, nil, &filesystem[0], uint32(len(filesystem)))
		if err != nil {
			return err
		}
		if windows.UTF16ToString(filesystem[:]) != "NTFS" {
			return fmt.Errorf("local storage requires NTFS")
		}
	}
	stage, object := dirs[0], dirs[1]
	if stage.VolumeSerialNumber != object.VolumeSerialNumber {
		return fmt.Errorf("staging and objects must use the same filesystem")
	}
	if stage.FileIndexHigh == object.FileIndexHigh && stage.FileIndexLow == object.FileIndexLow {
		return fmt.Errorf("staging and objects must be distinct directories")
	}
	return nil
}

func makeDirectory(parent directory, name string) error {
	desc, err := privateDescriptor()
	if err != nil {
		return err
	}
	file, err := openFileAt(parent, name, windows.FILE_GENERIC_READ, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE, desc)
	if err != nil {
		return err
	}
	return file.Close()
}

func privateDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	return windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;SY)(A;;FA;;;" + sid + ")")
}

func checkPrivate(file *os.File, _ os.FileInfo) error {
	var attrs windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &attrs); err != nil {
		return err
	}
	if attrs.FileAttributes&(windows.FILE_ATTRIBUTE_DEVICE|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errUnsafeEntry
	}
	if attrs.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 && attrs.NumberOfLinks != 1 {
		return errHardLink
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	desc, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := desc.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return errUnsafeEntry
	}
	dacl, _, err := desc.DACL()
	if err != nil || dacl == nil {
		return errUnsafeEntry
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return errUnsafeEntry
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return errUnsafeEntry
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return errUnsafeEntry
		}
	}
	return nil
}

// NTFS journals directory operations. Windows does not provide ordinary
// processes a directory flush analogous to fsync on a directory descriptor.
func syncDirectory(directory) error { return nil }

func publishRootIdentity(root directory, temp string) error {
	// Use the same write-through rename and final flush as blob publication.
	staged, info, err := openRegular(root, temp, true)
	if err != nil {
		return err
	}
	_, err = publish(root, temp, staged, info, root, rootIdentityFile)
	return errors.Join(err, staged.Close())
}

func syncRootIdentity(root directory) error {
	// A retry may find the final name after an earlier flush failed.
	file, _, err := openRegular(root, rootIdentityFile, true)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func createStage(dir directory, name string) (*os.File, error) {
	desc, err := privateDescriptor()
	if err != nil {
		return nil, err
	}
	return openFileAt(dir, name, windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE, desc)
}

func openRegular(dir directory, name string, commit bool) (*os.File, os.FileInfo, error) {
	access := uint32(windows.FILE_GENERIC_READ)
	options := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if commit {
		access |= windows.DELETE | windows.FILE_GENERIC_WRITE
		options |= windows.FILE_WRITE_THROUGH
	}
	file, err := openFileAt(dir, name, access, windows.FILE_OPEN, options, nil)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errUnsafeEntry
	}
	if err == nil {
		err = checkPrivate(file, info)
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, info, nil
}

func openFileAt(dir directory, name string, access, disposition, options uint32, desc *windows.SECURITY_DESCRIPTOR) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:") {
		return nil, errUnsafeEntry
	}
	entry, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		RootDirectory:      windows.Handle(dir.file.Fd()),
		ObjectName:         entry,
		Attributes:         windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		SecurityDescriptor: desc,
	}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const noFollow = windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &oa, &status, nil, 0, share, disposition, options|noFollow, 0, 0)
	if err != nil {
		if err == windows.STATUS_REPARSE_POINT_ENCOUNTERED {
			return nil, errUnsafeEntry
		}
		return nil, dosError(err)
	}
	return os.NewFile(uintptr(handle), name), nil
}

func publish(_ directory, _ string, staged *os.File, _ os.FileInfo, objects directory, blobID string) (bool, error) {
	// The kernel renames the verified source handle into the pinned objects
	// directory. A zero ReplaceIfExists flag preserves any destination.
	info := struct {
		ReplaceIfExists uint32
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [36]uint16
	}{RootDirectory: windows.Handle(objects.file.Fd()), FileNameLength: uint32(len(blobID) * 2)}
	for i := range len(blobID) {
		info.FileName[i] = uint16(blobID[i])
	}
	var status windows.IO_STATUS_BLOCK
	err := dosError(windows.NtSetInformationFile(windows.Handle(staged.Fd()), &status, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), windows.FileRenameInformation))
	if errors.Is(err, os.ErrExist) {
		return false, storage.ErrConflict
	}
	if err != nil {
		return false, err
	}
	return true, staged.Sync()
}

func unlinkFile(dir directory, name string) error {
	file, err := openFileAt(dir, name, windows.DELETE, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	if err != nil {
		return err
	}
	var status windows.IO_STATUS_BLOCK
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS)
	err = dosError(windows.NtSetInformationFile(windows.Handle(file.Fd()), &status, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx))
	return errors.Join(err, file.Close())
}

func dosError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}
