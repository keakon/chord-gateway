//go:build !windows

package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewConfigStoreRejectsUnsafePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("NewConfigStore error = %v, want a chmod 600 remediation", err)
	}
}

func TestNewConfigStoreRejectsUntrustedOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to change file ownership")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 12345, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(path); err == nil || !strings.Contains(err.Error(), "neither the running account nor root") {
		t.Fatalf("NewConfigStore error = %v, want an untrusted-owner rejection", err)
	}
}
