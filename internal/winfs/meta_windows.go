//go:build windows

package winfs

import (
	"os"
	"syscall"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// TimeNs 把 Windows FILETIME 转成 Unix 纳秒时间戳。
//
// syscall.Filetime.Nanoseconds 内部已经把起点从 1601 换算到 1970，并乘以 100，
// 因此这里直接返回即可，不能再减一次偏移。
func TimeNs(ft syscall.Filetime) int64 {
	return ft.Nanoseconds()
}

// StatFromFileInfo 把 os.FileInfo 映射为跨端 Stat。
func StatFromFileInfo(fi os.FileInfo, drive byte, slashPath string) proto.Stat {
	name := fi.Name()
	isDir := fi.IsDir()
	// WSL 在 NTFS 上把 symlink 存成 reparse point（IO_REPARSE_TAG_LX_SYMLINK），
	// Go 的 os.FileInfo 不会把它识别成 ModeSymlink（实测 lstat 报普通文件、大小 0，
	// 于是 ls -l 少一个 'l'、realpath 会返回链接自身）。这里补上属性位判定。
	isLink := fi.Mode()&os.ModeSymlink != 0
	if data, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok && data.FileAttributes&AttrReparse != 0 {
		isLink = true
	}
	readOnly := false
	mtime := fi.ModTime().UnixNano()
	atime := mtime
	ctime := mtime
	if data, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		readOnly = data.FileAttributes&AttrReadOnly != 0
		mtime = TimeNs(data.LastWriteTime)
		atime = TimeNs(data.LastAccessTime)
		ctime = TimeNs(data.CreationTime)
	}
	size := fi.Size()
	if isDir {
		size = 0
	}
	return proto.Stat{
		Mode:    ModeFromFileInfo(isDir, isLink, name, readOnly),
		Size:    size,
		MtimeNs: mtime,
		AtimeNs: atime,
		CtimeNs: ctime,
		Ino:     Ino(drive, slashPath),
		IsDir:   isDir,
		IsLink:  isLink,
	}
}

// DirEntryFromFindData 把 FindFirstFile 的数据映射为目录条目。
func DirEntryFromFindData(data *syscall.Win32finddata, drive byte, dirSlashPath, name string) proto.DirEntry {
	// 文件的真实大小写来自枚举结果，不能沿用调用方传入的名字。
	if onDisk := syscall.UTF16ToString(data.FileName[:]); onDisk != "" {
		name = onDisk
	}
	slashPath := dirSlashPath
	if slashPath != "/" {
		slashPath += "/"
	}
	slashPath += name
	size := int64(data.FileSizeHigh)<<32 | int64(data.FileSizeLow)
	if data.FileAttributes&AttrDirectory != 0 {
		size = 0
	}
	return proto.DirEntry{
		Name:    name,
		Mode:    ModeFromAttrs(data.FileAttributes, name),
		Size:    size,
		MtimeNs: TimeNs(data.LastWriteTime),
		Ino:     Ino(drive, slashPath),
	}
}
