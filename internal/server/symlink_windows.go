//go:build windows

package server

// symlink_windows.go 实现 /rpc/symlink：在 NTFS 上创建 **WSL 兼容**的符号链接。
//
// 为什么不用 CreateSymbolicLinkW：
//   - 需要 SeCreateSymbolicLinkPrivilege（管理员或开发者模式），普通用户会失败；
//   - Windows 符号链接会被 9P 解析成“宿主符号链接”，相对路径语义与 POSIX 不完全一致。
//
// WSL 自己的做法是写一个 reparse point，tag 为 IO_REPARSE_TAG_LX_SYMLINK，
// 负载是 { u32 version=2, UTF-8 target }。这个 tag 不是 name surrogate，
// 写它不需要额外权限，并且 9P/WSL 两侧都按 POSIX 语义解释（相对目标是相对链接所在目录）。
//
// 失败时依次退到 CreateSymbolicLinkW，再失败就把 errno 交回 WSL 侧（那边会回落真实
// symlink(2)，即 9P）——保证「最坏情况跟今天一样」，不会更差。

import (
	"encoding/binary"
	"os"
	"syscall"
	"unsafe"
)

var binaryLE = binary.LittleEndian

const (
	ioReparseTagLXSymlink = 0xA000001D
	fsctlSetReparsePoint  = 0x000900A4
	lxSymlinkVersion      = 2
)

var (
	procDeviceIoControl              = syscall.NewLazyDLL("kernel32.dll").NewProc("DeviceIoControl")
	procCreateSymbolicLinkW          = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateSymbolicLinkW")
	fileFlagOpenReparsePoint uint32  = 0x00200000
	fileFlagBackupSemantics  uint32  = 0x02000000
	createNewFile            uint32  = 1
	symlinkFlagDirectory     uintptr = 0x1
	symlinkFlagAllowUnpriv   uintptr = 0x2
)

// createLXSymlink 在 winPath 处创建指向 target 的 WSL 风格符号链接。
func createLXSymlink(winPath, target string) error {
	if err := writeLXReparse(winPath, target); err == nil {
		return nil
	}
	// 退路一：Windows 原生符号链接（需要权限，通常只有管理员/开发者模式可用）。
	return createWindowsSymlink(winPath, target)
}

// writeLXReparse 直接写 LX_SYMLINK 重解析点。
func writeLXReparse(winPath, target string) error {
	pathp, err := syscall.UTF16PtrFromString(winPath)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(pathp,
		syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|fileShareDelete,
		nil,
		createNewFile,
		fileFlagOpenReparsePoint|fileFlagBackupSemantics,
		0)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)

	// REPARSE_DATA_BUFFER 头 8 字节 + 负载（version + target）
	payload := 4 + len(target)
	buf := make([]byte, 8+payload)
	binaryLE.PutUint32(buf[0:], ioReparseTagLXSymlink)
	binaryLE.PutUint16(buf[4:], uint16(payload))
	binaryLE.PutUint16(buf[6:], 0)
	binaryLE.PutUint32(buf[8:], lxSymlinkVersion)
	copy(buf[12:], target)

	var returned uint32
	rc, _, callErr := procDeviceIoControl.Call(
		uintptr(h),
		uintptr(fsctlSetReparsePoint),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0, 0,
		uintptr(unsafe.Pointer(&returned)),
		0)
	if rc == 0 {
		_ = syscall.CloseHandle(h)
		_ = os.Remove(winPath) // 失败时别留下空文件
		return callErr
	}
	return nil
}

func createWindowsSymlink(winPath, target string) error {
	targetp, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	pathp, err := syscall.UTF16PtrFromString(winPath)
	if err != nil {
		return err
	}
	// 目标是否存在/是不是目录会影响 flags；用 allow-unprivileged 尽量不依赖权限。
	flags := uintptr(symlinkFlagAllowUnpriv)
	if fi, statErr := os.Stat(target); statErr == nil && fi.IsDir() {
		flags |= symlinkFlagDirectory
	}
	rc, _, callErr := procCreateSymbolicLinkW.Call(
		uintptr(unsafe.Pointer(pathp)),
		uintptr(unsafe.Pointer(targetp)),
		flags)
	if rc == 0 {
		return callErr
	}
	return nil
}
