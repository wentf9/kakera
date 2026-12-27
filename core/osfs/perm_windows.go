//go:build windows

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"unsafe"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/windows"
)

const (
	winShareAll      uint32 = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	winNoFollowFlags uint32 = windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_ANONYMOUS
	winTightenAccess uint32 = windows.READ_CONTROL | windows.WRITE_DAC | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
)

func tightenDirOwnerOnlyOS(nativeDir string) error {
	pathPtr, err := windows.UTF16PtrFromString(normalizeWin32LongPath(nativeDir))
	if err != nil {
		return mapOSError(err)
	}
	h, err := windows.CreateFile(
		pathPtr,
		winTightenAccess,
		winShareAll,
		nil,
		windows.OPEN_EXISTING,
		winNoFollowFlags|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return mapOSError(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return tightenHandleWin(h, nativeDir, true)
}

func tightenFileOwnerOnlyOS(nativeDir string, dest pathalg.LocalRootedDest) error {
	osRoot, err := os.OpenRoot(nativeDir)
	if err != nil {
		return mapRootOpenError(nativeDir, err)
	}
	defer func() { _ = osRoot.Close() }()

	if err := rejectParentSymlinks(osRoot, dest, true); err != nil {
		return err
	}
	parentFile, err := osRoot.Open(parentRel(dest))
	if err != nil {
		return mapOSError(err)
	}
	defer func() { _ = parentFile.Close() }()

	h, err := ntOpenLeafHandleWin(parentFile, dest.Base(), winTightenAccess)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return tightenHandleWin(h, dest.SlashPath(), false)
}

func ntOpenLeafHandleWin(parentFile *os.File, leaf string, access uint32) (windows.Handle, error) {
	conn, err := parentFile.SyscallConn()
	if err != nil {
		return windows.InvalidHandle, mapOSError(err)
	}
	h := windows.InvalidHandle
	var openErr error
	ctrlErr := conn.Control(func(parentFD uintptr) {
		h, openErr = ntCreateAtHandleWin(windows.Handle(parentFD), leaf, access)
	})
	if ctrlErr != nil {
		return windows.InvalidHandle, mapOSError(ctrlErr)
	}
	if openErr != nil {
		return windows.InvalidHandle, openErr
	}
	return h, nil
}

func ntCreateAtHandleWin(dirHandle windows.Handle, leaf string, access uint32) (windows.Handle, error) {
	ntName, err := windows.NewNTUnicodeString(leaf)
	if err != nil {
		return windows.InvalidHandle, mapOSError(err)
	}
	sqos := windows.SECURITY_QUALITY_OF_SERVICE{
		Length:              uint32(unsafe.Sizeof(windows.SECURITY_QUALITY_OF_SERVICE{})),
		ImpersonationLevel:  windows.SecurityAnonymous,
		ContextTrackingMode: windows.SECURITY_STATIC_TRACKING,
	}
	oa := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: dirHandle,
		ObjectName:    ntName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		SecurityQoS:   &sqos,
	}
	opts := uint32(windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_FOR_BACKUP_INTENT)
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access, &oa, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL, winShareAll, windows.FILE_OPEN, opts, 0, 0)
	if errors.Is(err, windows.STATUS_INVALID_PARAMETER) {
		oa.Attributes &^= windows.OBJ_DONT_REPARSE
		err = windows.NtCreateFile(&h, access, &oa, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL, winShareAll, windows.FILE_OPEN, opts|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	}
	runtime.KeepAlive(ntName)
	runtime.KeepAlive(&sqos)
	runtime.KeepAlive(&oa)
	if err != nil {
		return windows.InvalidHandle, mapOSError(err)
	}
	return h, nil
}

func tightenHandleWin(h windows.Handle, label string, expectDir bool) error {
	if ft, err := windows.GetFileType(h); err != nil {
		return mapOSError(err)
	} else if ft != windows.FILE_TYPE_DISK {
		return fmt.Errorf("%w: %q is not a disk file or directory", ports.ErrInvalidArgument, label)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return mapOSError(err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%w: %q is a symlink or reparse point", ports.ErrPathEscape, label)
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != expectDir {
		return fmt.Errorf("%w: %q file/directory kind mismatch", ports.ErrInvalidArgument, label)
	}
	inherit := uint32(windows.NO_INHERITANCE)
	if expectDir {
		inherit = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	return applyOwnerOnlyDACLWin(h, label, inherit)
}

func applyOwnerOnlyDACLWin(handle windows.Handle, label string, inheritance uint32) error {
	currSID, err := currentProcessUserSIDWin()
	if err != nil {
		return err
	}
	if err := verifyTrustedOwnerWin(handle, currSID, label); err != nil {
		return err
	}
	sd, err := buildOwnerOnlySDWin(currSID, inheritance)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("%w: failed to extract owner-only DACL", fs.ErrPermission)
	}
	err = windows.SetSecurityInfo(
		handle,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	runtime.KeepAlive(sd)
	if err != nil {
		return mapOSError(fmt.Errorf("osfs: SetSecurityInfo on %q: %w", label, err))
	}
	return nil
}

func verifyTrustedOwnerWin(handle windows.Handle, currSID *windows.SID, label string) error {
	curSD, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || curSD == nil {
		return mapOSError(fmt.Errorf("osfs: GetSecurityInfo on %q: %w", label, err))
	}
	owner, _, oErr := curSD.Owner()
	if oErr != nil || owner == nil || !isTrustedPrincipalSIDWin(owner, currSID) {
		return fmt.Errorf("%w: refusing to tighten permissions on %q: not owned by current user", fs.ErrPermission, label)
	}
	return nil
}

func currentProcessUserSIDWin() (*windows.SID, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return nil, mapOSError(fmt.Errorf("osfs: OpenProcessToken: %w", err))
	}
	defer func() { _ = tok.Close() }()
	tu, err := tok.GetTokenUser()
	if err != nil || tu == nil || tu.User.Sid == nil {
		return nil, mapOSError(fmt.Errorf("osfs: GetTokenUser: %w", err))
	}
	return tu.User.Sid.Copy()
}

func isTrustedPrincipalSIDWin(sid, currSID *windows.SID) bool {
	return sid != nil && sid.IsValid() &&
		(sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
			(currSID != nil && currSID.IsValid() && sid.Equals(currSID)))
}

func buildOwnerOnlySDWin(ownerSID *windows.SID, inheritance uint32) (*windows.SECURITY_DESCRIPTOR, error) {
	sysSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, mapOSError(err)
	}
	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(ownerSID),
			},
		},
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
				TrusteeValue: windows.TrusteeValueFromSID(sysSID),
			},
		},
	}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return nil, mapOSError(err)
	}
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return nil, mapOSError(err)
	}
	if err := errors.Join(
		sd.SetOwner(ownerSID, false),
		sd.SetDACL(dacl, true, false),
		sd.SetControl(windows.SE_DACL_PROTECTED, windows.SE_DACL_PROTECTED),
	); err != nil {
		return nil, mapOSError(err)
	}
	relSD, err := sd.ToSelfRelative()
	runtime.KeepAlive(ownerSID)
	runtime.KeepAlive(sysSID)
	runtime.KeepAlive(dacl)
	runtime.KeepAlive(sd)
	return relSD, mapOSError(err)
}
