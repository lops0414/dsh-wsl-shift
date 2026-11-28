//go:build windows

package server

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// Windows 错误码（Go 的 syscall 包没有导出全部常量，这里补齐用到的部分）。
const (
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
	errHandleDiskFull   = syscall.Errno(39)
	errInvalidParameter = syscall.Errno(87)
	errDiskFull         = syscall.Errno(112)
	errInvalidName      = syscall.Errno(123)
	errBadPathname      = syscall.Errno(161)
	errDirectory        = syscall.Errno(267)
	errTooManyOpenFiles = syscall.Errno(4)
	errWriteProtect     = syscall.Errno(19)
	errNotSameDevice    = syscall.Errno(17)
)

// errnoOf 把 Windows / Go 错误映射成 Linux errno。
func errnoOf(err error) proto.Errno {
	if err == nil {
		return proto.ErrnoNone
	}
	if errors.Is(err, os.ErrNotExist) {
		return proto.ErrnoNoEnt
	}
	if errors.Is(err, os.ErrPermission) {
		return proto.ErrnoAcces
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ERROR_FILE_NOT_FOUND, syscall.ERROR_PATH_NOT_FOUND:
			return proto.ErrnoNoEnt
		case syscall.ERROR_ACCESS_DENIED:
			return proto.ErrnoAcces
		case syscall.ERROR_ALREADY_EXISTS, syscall.ERROR_FILE_EXISTS:
			return proto.ErrnoExist
		case syscall.ERROR_DIR_NOT_EMPTY:
			return proto.ErrnoNoTEmpty
		case errDirectory:
			return proto.ErrnoNotDir
		case errSharingViolation, errLockViolation:
			return proto.ErrnoBusy
		case errDiskFull, errHandleDiskFull:
			return proto.ErrnoNoSpc
		case errInvalidName, errInvalidParameter, errBadPathname:
			return proto.ErrnoInval
		case errTooManyOpenFiles:
			return proto.ErrnoTooMany
		case errWriteProtect:
			return proto.ErrnoRoFS
		case errNotSameDevice:
			return proto.ErrnoXDev
		case syscall.ERROR_OPERATION_ABORTED:
			return proto.ErrnoAgain
		}
	}
	return proto.ErrnoIO
}

// errnoError 把 error 包装成带 errno 的业务错误，消息里保留原始错误。
func errnoError(err error, what string) *proto.Error {
	return &proto.Error{Errno: errnoOf(err), Msg: fmt.Sprintf("%s: %v", what, err)}
}
