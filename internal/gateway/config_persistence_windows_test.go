//go:build windows

package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func setTestConfigACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestConfigPermissionACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	userSID := user.User.Sid.String()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	setTestConfigACL(t, path, fmt.Sprintf("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;%s)(A;;FR;;;WD)", userSID))
	if err := checkConfigPermissions(file); err == nil || !strings.Contains(err.Error(), "other than the running account") {
		t.Fatalf("unsafe ACL error = %v, want broad-principal rejection", err)
	}

	setTestConfigACL(t, path, fmt.Sprintf("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;%s)", userSID))
	if err := checkConfigPermissions(file); err != nil {
		t.Fatalf("restricted ACL rejected: %v", err)
	}
}

func TestConfigPermissionACLWritebackKeepsRestrictedDACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setTestConfigACL(t, path, fmt.Sprintf("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;%s)", user.User.Sid.String()))

	store, err := NewConfigStore(path)
	if err != nil {
		t.Fatalf("NewConfigStore before writeback: %v", err)
	}
	if _, err := store.Commit(context.Background(), testConfigMutation("chord_path", "C:\\example")); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, err := NewConfigStore(path); err != nil {
		t.Fatalf("NewConfigStore after writeback: %v", err)
	}
}
