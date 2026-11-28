//go:build windows

package server

// openfile_windows.go 提供「允许删除共享」的文件打开。
//
// 为什么不能用 os.OpenFile：Go 在 Windows 上固定用 FILE_SHARE_READ|FILE_SHARE_WRITE，
// **不带 FILE_SHARE_DELETE**。于是只要服务端还持有句柄，别的进程（或同一个程序）
// 对这个文件做 unlink/rename 就会失败。实测 `git init` / `git commit` 会在
// `.git/HEAD.lock` 上直接报 “Device or resource busy”，因为 git 先创建锁文件、
// 再用 rename 覆盖目标；而我们的句柄把删除挡掉了。
//
// 这里直接用 CreateFile 显式带上 FILE_SHARE_DELETE，其余语义与 os.OpenFile 一致。

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	fileShareDelete = 0x00000004
	// 与 syscall 包保持一致，但不导出，故在此重复声明。
	accessGenericRead  = 0x80000000
	accessGenericWrite = 0x40000000
	fileAppendData     = 0x00000004
	fileFlagBackupSem  = 0x02000000
	openExisting       = 3
	createAlways       = 2
	createNew          = 1
	openAlways         = 4
	truncateExisting   = 5
)

// openFileShared 打开 winPath，句柄带 DELETE 共享位。
// osFlags 语义与 os.OpenFile 相同（os.O_RDONLY 等）。
func openFileShared(winPath string, osFlags int, perm os.FileMode) (*os.File, error) {
	var access uint32
	switch osFlags & (os.O_WRONLY | os.O_RDWR) {
	case os.O_WRONLY:
		access = accessGenericWrite
	case os.O_RDWR:
		access = accessGenericRead | accessGenericWrite
	default:
		access = accessGenericRead
	}

	var create uint32
	createNewFile := osFlags&os.O_CREATE != 0
	truncate := osFlags&os.O_TRUNC != 0
	exclusive := osFlags&os.O_EXCL != 0
	switch {
	case createNewFile && exclusive:
		create = createNew
	case createNewFile && truncate:
		create = createAlways
	case createNewFile:
		create = openAlways
	case truncate:
		create = truncateExisting
	default:
		create = openExisting
	}

	pathp, err := syscall.UTF16PtrFromString(winPath)
	if err != nil {
		return nil, err
	}
	attrs := uint32(syscall.FILE_ATTRIBUTE_NORMAL)
	if perm.IsDir() {
		attrs = syscall.FILE_ATTRIBUTE_DIRECTORY
	}
	share := uint32(syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | fileShareDelete)

	h, err := syscall.CreateFile(pathp, access, share, nil, create, attrs, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), winPath), nil
}

// 确保未使用的常量不会触发编译错误（保留可读性）。
var _ = unsafe.Pointer(nil)
var _ = fileFlagBackupSem
var _ = fileAppendData
