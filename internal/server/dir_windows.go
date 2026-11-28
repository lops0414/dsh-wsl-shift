//go:build windows

package server

import (
	"syscall"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"github.com/xiaoy/dsh-wsl-shift/internal/winfs"
)

// readDir 用 FindFirstFile 一次枚举拿到全部元数据（避免逐条 Lstat）。
func readDir(winPath string, drive byte, slashPath string) ([]proto.DirEntry, error) {
	pattern := winPath
	if len(pattern) == 0 || pattern[len(pattern)-1] != '\\' {
		pattern += `\`
	}
	pattern += "*"
	ptr, err := syscall.UTF16PtrFromString(pattern)
	if err != nil {
		return nil, err
	}
	var data syscall.Win32finddata
	h, err := syscall.FindFirstFile(ptr, &data)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.FindClose(h) }()

	entries := make([]proto.DirEntry, 0, 64)
	for {
		name := syscall.UTF16ToString(data.FileName[:])
		if name != "" && name != "." && name != ".." {
			entries = append(entries, winfs.DirEntryFromFindData(&data, drive, slashPath, name))
		}
		if err := syscall.FindNextFile(h, &data); err != nil {
			if err == syscall.ERROR_NO_MORE_FILES {
				break
			}
			return nil, err
		}
	}
	return entries, nil
}
