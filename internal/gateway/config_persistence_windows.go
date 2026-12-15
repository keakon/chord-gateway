//go:build windows

package gateway

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func checkConfigPermissions(file *os.File) error {
	sd, err := windows.GetSecurityInfo(
		windows.Handle(file.Fd()),
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("read configuration ACL: %w", err)
	}
	if sd == nil {
		return fmt.Errorf("configuration must have a restricted DACL")
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read configuration DACL: %w", err)
	}
	if acl == nil {
		return fmt.Errorf("configuration must have a restricted DACL")
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read configuration owner: %w", err)
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("read current account: %w", err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return fmt.Errorf("resolve SYSTEM account: %w", err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return fmt.Errorf("resolve Administrators group: %w", err)
	}
	isTrusted := func(sid *windows.SID) bool {
		return sid.Equals(user.User.Sid) || sid.Equals(system) || sid.Equals(admins)
	}
	if owner == nil || !isTrusted(owner) {
		return fmt.Errorf("configuration must be owned by the running account, SYSTEM, or Administrators")
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return fmt.Errorf("read configuration ACL entry: %w", err)
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("configuration ACL contains an unsupported access rule; restrict the file ACL")
		}
		if ace.Mask == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsValid() || !isTrusted(sid) {
			return fmt.Errorf("configuration ACL grants access to principals other than the running account, SYSTEM, or Administrators; restrict the file ACL")
		}
	}
	return nil
}

func protectConfigTemporary(f *os.File, path string, _ os.FileMode) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read configuration ACL: %w", err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read configuration DACL: %w", err)
	}
	if acl == nil {
		return fmt.Errorf("configuration must have a restricted DACL")
	}
	return windows.SetNamedSecurityInfo(f.Name(), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
func replaceConfigFile(temp, path string) (CommitOutcome, error) {
	from, err := windows.UTF16PtrFromString(temp)
	if err != nil {
		return CommitOutcome{BeforeReplace}, err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return CommitOutcome{BeforeReplace}, err
	}
	if err = windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return CommitOutcome{Replaced}, fmt.Errorf("replace configuration: %w", err)
	}
	return CommitOutcome{Durable}, nil
}
