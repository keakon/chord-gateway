//go:build darwin

package gateway

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	darwinAttrListBitmapCount = 5
	darwinAttrReferenceOffset = 4
	darwinAttrReferenceSize   = 8
	darwinAttributeSetSize    = 20
	darwinACLQueryBufferSize  = 64 * 1024

	darwinFilesecMagic      = 0x012cc16d
	darwinFilesecHeaderSize = 44
	darwinFilesecCountField = 36
	darwinFilesecNoACL      = 0xffffffff
)

type darwinAttrList struct {
	bitmapCount uint16
	reserved    uint16
	commonAttr  uint32
	volAttr     uint32
	dirAttr     uint32
	fileAttr    uint32
	forkAttr    uint32
}

type darwinGetAttrListFunc func(file *os.File, commonAttr uint32, buf []byte) error

func checkConfigExtendedACL(file *os.File) error {
	present, err := configHasExtendedACL(file)
	if err != nil {
		return err
	}
	if present {
		return fmt.Errorf("configuration file has extended ACL entries; remove them with chmod -N %q", file.Name())
	}
	return nil
}

func configHasExtendedACL(file *os.File) (bool, error) {
	return configHasExtendedACLWith(file, darwinFgetattrlist)
}

func configHasExtendedACLWith(file *os.File, getattr darwinGetAttrListFunc) (bool, error) {
	// A direct query reports an empty reference when an ACL-capable volume has no ACL.
	present, err := darwinExtendedACLPresent(file, unix.ATTR_CMN_EXTENDED_SECURITY, getattr)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
		// Volumes without ACL support, such as exFAT, reject the direct query.
		// The returned-attribute set lets them report that no ACL is present.
		present, err = darwinExtendedACLPresent(file, unix.ATTR_CMN_RETURNED_ATTRS|unix.ATTR_CMN_EXTENDED_SECURITY, getattr)
	}
	if err != nil {
		return false, fmt.Errorf("check configuration ACL: %w", err)
	}
	return present, nil
}

func darwinExtendedACLPresent(file *os.File, commonAttr uint32, getattr darwinGetAttrListFunc) (bool, error) {
	buf := make([]byte, darwinACLQueryBufferSize)
	if err := getattr(file, commonAttr, buf); err != nil {
		return false, err
	}
	resultSize := int64(binary.NativeEndian.Uint32(buf[:4]))
	refOffset := int64(darwinAttrReferenceOffset)
	if commonAttr&unix.ATTR_CMN_RETURNED_ATTRS != 0 {
		if resultSize < refOffset+darwinAttributeSetSize || resultSize > int64(len(buf)) {
			return false, fmt.Errorf("invalid fgetattrlist result length %d", resultSize)
		}
		if binary.NativeEndian.Uint32(buf[refOffset:])&unix.ATTR_CMN_EXTENDED_SECURITY == 0 {
			return false, nil
		}
		refOffset += darwinAttributeSetSize
	}
	if resultSize < refOffset+darwinAttrReferenceSize || resultSize > int64(len(buf)) {
		return false, fmt.Errorf("invalid fgetattrlist result length %d", resultSize)
	}
	ref := buf[refOffset : refOffset+darwinAttrReferenceSize]
	dataOffset := int32(binary.NativeEndian.Uint32(ref[:4]))
	dataSize := binary.NativeEndian.Uint32(ref[4:])
	if dataSize == 0 {
		return false, nil
	}
	dataStart := refOffset + int64(dataOffset)
	dataEnd := dataStart + int64(dataSize)
	if dataOffset < darwinAttrReferenceSize || dataEnd > resultSize {
		return false, fmt.Errorf("invalid extended-security attribute reference")
	}
	return true, nil
}

func darwinFgetattrlist(file *os.File, commonAttr uint32, buf []byte) error {
	attrs := darwinAttrList{bitmapCount: darwinAttrListBitmapCount, commonAttr: commonAttr}
	_, _, errno := unix.Syscall9(
		//lint:ignore SA1019 libSystem exposes fgetattrlist, but x/sys has no CGO-free wrapper for it.
		uintptr(unix.SYS_FGETATTRLIST),
		file.Fd(),
		uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
		0, 0, 0, 0,
	)
	runtime.KeepAlive(file)
	runtime.KeepAlive(&attrs)
	runtime.KeepAlive(buf)
	if errno != 0 {
		return fmt.Errorf("fgetattrlist: %w", errno)
	}
	return nil
}

// removeConfigExtendedACL drops all ACL entries, including ones inherited from
// the directory, so a rewritten configuration passes the startup check.
func removeConfigExtendedACL(file *os.File) error {
	attrBuf := make([]byte, darwinAttrReferenceSize+darwinFilesecHeaderSize)
	binary.NativeEndian.PutUint32(attrBuf[:4], darwinAttrReferenceSize)
	binary.NativeEndian.PutUint32(attrBuf[4:8], darwinFilesecHeaderSize)
	filesec := attrBuf[darwinAttrReferenceSize:]
	binary.NativeEndian.PutUint32(filesec[:4], darwinFilesecMagic)
	binary.NativeEndian.PutUint32(filesec[darwinFilesecCountField:], darwinFilesecNoACL)
	attrs := darwinAttrList{bitmapCount: darwinAttrListBitmapCount, commonAttr: unix.ATTR_CMN_EXTENDED_SECURITY}
	_, _, errno := unix.Syscall9(
		//lint:ignore SA1019 libSystem exposes fsetattrlist, but x/sys has no CGO-free wrapper for it.
		uintptr(unix.SYS_FSETATTRLIST),
		file.Fd(),
		uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&attrBuf[0])),
		uintptr(len(attrBuf)),
		0,
		0, 0, 0, 0,
	)
	runtime.KeepAlive(file)
	runtime.KeepAlive(&attrs)
	runtime.KeepAlive(attrBuf)
	if errno != 0 {
		return fmt.Errorf("remove configuration ACL with fsetattrlist: %w", errno)
	}
	return nil
}
