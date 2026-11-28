//go:build linux

package main

// ops.go 是 namespace 级操作（mkdir/rmdir/unlink/rename/truncate/access/opendir）。
// 每个函数返回 (errno, handled)；handled=false 表示交给真实 libc。

import (
	"net/url"
	"strconv"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

func mkdirPath(p string, mode uint32) (int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	form.Set("mode", strconv.FormatUint(uint64(mode&0o777), 10))
	if _, errno := rpc("mkdir", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	shadowMkdir(drive, slash)
	invalidateStat(drive, slash)
	return 0, true
}

// symlinkPath 在远端创建符号链接。target 原样传给服务端（相对/绝对都可以）：
// 服务端写成 WSL 兼容的 LX reparse point，因此 9P 与 readlink 都能正确解析。
func symlinkPath(target, linkPath string) (int32, bool) {
	drive, slash, ok := parseMountPath(linkPath)
	if !ok {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	form.Set("target", target)
	if _, errno := rpc("symlink", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	// 让影子目录与缓存立刻反映新链接（否则目录清单要等 TTL 才看见它）。
	invalidateStat(drive, slash)
	invalidateDirTTL(drive, parentSlash(slash))
	return 0, true
}

func rmdirPath(p string) (int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	if _, errno := rpc("rmdir", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	shadowRemove(drive, slash)
	invalidateStat(drive, slash)
	return 0, true
}

func unlinkPath(p string) (int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	if _, errno := rpc("unlink", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	shadowRemove(drive, slash)
	invalidateStat(drive, slash)
	return 0, true
}

func renamePath(from, to string) (int32, bool) {
	fromDrive, fromSlash, ok := parseMountPath(from)
	if !ok {
		return 0, false
	}
	toDrive, toSlash, ok := parseMountPath(to)
	if !ok || toDrive != fromDrive {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(fromDrive))
	form.Set("path", fromSlash)
	form.Set("to", toSlash)
	if _, errno := rpc("rename", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	shadowRename(fromDrive, fromSlash, toSlash)
	invalidateStat(fromDrive, fromSlash)
	invalidateStat(toDrive, toSlash)
	return 0, true
}

func truncatePath(p string, size int64) (int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0, false
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	form.Set("size", strconv.FormatInt(size, 10))
	if _, errno := rpc("truncate", form); errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	invalidateStat(drive, slash)
	return 0, true
}

func accessPath(p string, mode int32) (int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0, false
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 {
		if isTransport(errno) {
			return 0, false
		}
		return errno, true
	}
	const wOK = 2
	if mode&wOK != 0 && (st.Mode&0o222) == 0 {
		return int32(proto.ErrnoAcces), true
	}
	return 0, true
}

func openDirPath(p string) (string, int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return "", 0, false
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 {
		if isTransport(errno) {
			return "", 0, false
		}
		return "", errno, true
	}
	if !st.IsDir {
		return "", int32(proto.ErrnoNotDir), true
	}
	shadow, serr := ensureShadowDir(drive, slash)
	if serr != nil {
		if he, ok := serr.(*hookError); ok {
			if isTransport(he.errno) {
				return "", 0, false
			}
			return "", he.errno, true
		}
		return "", 0, false
	}
	return shadow, 0, true
}
