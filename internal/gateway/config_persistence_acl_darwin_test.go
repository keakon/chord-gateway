//go:build darwin

package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	darwinTestACEPermit      = 0x1
	darwinTestACEFileInherit = 0x20
)

func TestNewConfigStoreRejectsExtendedACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	addDarwinTestACL(t, file, darwinTestACEPermit)
	if chmodErr := file.Chmod(0o600); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	info, statErr := file.Stat()
	if statErr != nil {
		t.Fatal(statErr)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("permissions after chmod = %04o, want 0600", got)
	}

	if _, err := NewConfigStore(path); err == nil || !strings.Contains(err.Error(), "extended ACL") {
		t.Fatalf("NewConfigStore error = %v, want an extended ACL rejection", err)
	}
}

func TestNewConfigStoreAcceptsFileWithoutExtendedACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(path); err != nil {
		t.Fatalf("NewConfigStore error = %v, want a normal configuration file to pass", err)
	}
}

func TestConfigWritebackDropsInheritedACL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("ims: {wechat: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Only files created after this point inherit the directory entry.
	dirFile, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addDarwinTestACL(t, dirFile, darwinTestACEPermit|darwinTestACEFileInherit)
	dirFile.Close()

	store, err := NewConfigStore(path)
	if err != nil {
		t.Fatalf("NewConfigStore before writeback: %v", err)
	}
	if _, err := store.Commit(context.Background(), testConfigMutation("chord_path", "/tmp/example")); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	rewritten, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rewritten.Close()
	if present, err := configHasExtendedACL(rewritten); err != nil || present {
		t.Fatalf("rewritten configuration ACL present=%v error=%v, want no ACL", present, err)
	}
	if _, err := NewConfigStore(path); err != nil {
		t.Fatalf("NewConfigStore after writeback: %v", err)
	}
}

func TestConfigACLCheckFallsBackOnVolumesWithoutACLSupport(t *testing.T) {
	file, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	returnedOnly := func(returned uint32, aclSize uint32) darwinGetAttrListFunc {
		return func(_ *os.File, commonAttr uint32, buf []byte) error {
			if commonAttr&unix.ATTR_CMN_RETURNED_ATTRS == 0 {
				return unix.EINVAL
			}
			size := uint32(darwinAttrReferenceOffset + darwinAttributeSetSize)
			binary.NativeEndian.PutUint32(buf[4:], returned)
			if returned&unix.ATTR_CMN_EXTENDED_SECURITY != 0 {
				ref := buf[size:]
				binary.NativeEndian.PutUint32(ref[:4], darwinAttrReferenceSize)
				binary.NativeEndian.PutUint32(ref[4:8], aclSize)
				size += darwinAttrReferenceSize + aclSize
			}
			binary.NativeEndian.PutUint32(buf[:4], size)
			return nil
		}
	}

	present, err := configHasExtendedACLWith(file, returnedOnly(unix.ATTR_CMN_RETURNED_ATTRS, 0))
	if err != nil || present {
		t.Fatalf("unsupported volume present=%v error=%v, want no ACL", present, err)
	}
	present, err = configHasExtendedACLWith(file, returnedOnly(unix.ATTR_CMN_RETURNED_ATTRS|unix.ATTR_CMN_EXTENDED_SECURITY, 68))
	if err != nil || !present {
		t.Fatalf("returned ACL present=%v error=%v, want an ACL", present, err)
	}
	failure := func(*os.File, uint32, []byte) error { return unix.EIO }
	if _, err := configHasExtendedACLWith(file, failure); !errors.Is(err, unix.EIO) {
		t.Fatalf("query failure error = %v, want EIO", err)
	}
}

func addDarwinTestACL(t *testing.T, file *os.File, aceFlags uint32) {
	t.Helper()

	const (
		fileSecMagic = 0x012cc16d
		fileSecSize  = 68
	)
	fileSec := make([]byte, fileSecSize)
	binary.NativeEndian.PutUint32(fileSec[:4], fileSecMagic)
	binary.NativeEndian.PutUint32(fileSec[36:40], 1)
	fileSec[44] = 1
	binary.NativeEndian.PutUint32(fileSec[60:64], aceFlags)
	binary.NativeEndian.PutUint32(fileSec[64:68], 2)

	attrBuf := make([]byte, 8+len(fileSec))
	binary.NativeEndian.PutUint32(attrBuf[:4], 8)
	binary.NativeEndian.PutUint32(attrBuf[4:8], uint32(len(fileSec)))
	copy(attrBuf[8:], fileSec)
	attrs := darwinAttrList{
		bitmapCount: darwinAttrListBitmapCount,
		commonAttr:  unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	_, _, errno := unix.Syscall9(
		//lint:ignore SA1019 Use fsetattrlist to create an ACL fixture without CGO or a subprocess.
		uintptr(unix.SYS_FSETATTRLIST),
		file.Fd(),
		uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&attrBuf[0])),
		uintptr(len(attrBuf)),
		0,
		0, 0, 0, 0,
	)
	if errno != 0 {
		t.Fatalf("set test ACL with fsetattrlist: %v", errno)
	}
}
