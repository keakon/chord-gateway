//go:build !windows

package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func checkConfigPermissions(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("check file permissions: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify configuration file owner")
	}
	if owner := stat.Uid; owner != uint32(os.Geteuid()) && owner != 0 {
		return fmt.Errorf("owner UID %d is neither the running account nor root", owner)
	}
	if mode := info.Mode().Perm(); mode&0o066 != 0 {
		return fmt.Errorf("permissions %04o grant group or other read/write access; run chmod 600 %q", mode, file.Name())
	}
	if err := checkConfigExtendedACL(file); err != nil {
		return err
	}
	return nil
}

func protectConfigTemporary(f *os.File, _ string, mode os.FileMode) error {
	if err := f.Chmod(mode.Perm() & 0o600); err != nil {
		return err
	}
	// On macOS a new file inherits directory ACL entries, which would expose
	// the rewritten configuration and fail the next startup check.
	present, err := configHasExtendedACL(f)
	if err != nil {
		return err
	}
	if present {
		return removeConfigExtendedACL(f)
	}
	return nil
}
func replaceConfigFile(temp, path string) (CommitOutcome, error) {
	if err := os.Rename(temp, path); err != nil {
		return CommitOutcome{BeforeReplace}, fmt.Errorf("replace configuration: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return CommitOutcome{Replaced}, fmt.Errorf("open configuration directory: %w", err)
	}
	defer dir.Close()
	if err = dir.Sync(); err != nil {
		return CommitOutcome{Replaced}, fmt.Errorf("sync configuration directory: %w", err)
	}
	return CommitOutcome{Durable}, nil
}
