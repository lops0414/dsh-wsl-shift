// Package winfs 负责 Windows 路径的校验、拼接与元数据映射。
//
// 安全约束：请求只能落在白名单盘符内，且不允许 `..` / 盘符注入 / 交替数据流（`:`）
// / 通配符。所有路径在拼成 Windows 形式后都会加上 `\\?\` 前缀，以支持超长路径并
// 关闭 Win32 层的设备名与通配符解释。
package winfs

import (
	"errors"
	"hash/fnv"
	"path"
	"strings"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// 常见校验错误。调用方把它们映射成 errno。
var (
	ErrBadDrive = errors.New("winfs: invalid drive")
	ErrBadPath  = errors.New("winfs: invalid path")
)

// ValidateDrive 校验盘符，返回大写字母。
func ValidateDrive(drive string) (byte, error) {
	if len(drive) != 1 {
		return 0, ErrBadDrive
	}
	c := drive[0]
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	if c < 'A' || c > 'Z' {
		return 0, ErrBadDrive
	}
	return c, nil
}

// forbidden 是 Win32 文件名层面不可能出现、或会改变语义的字符。
func forbidden(b byte) bool {
	switch b {
	case 0, '\\', ':', '*', '?', '"', '<', '>', '|':
		return true
	}
	return b < 0x20 || b == 0x7f
}

// ValidateSlashPath 校验斜杠形式的工作区相对路径（以 `/` 开头，表示盘内绝对路径）。
// 允许末尾一个 `/`（表示目录），但拒绝 `//`、`.`、`..` 与 Win32 非法字符。
func ValidateSlashPath(p string) error {
	if p == "" || p[0] != '/' {
		return ErrBadPath
	}
	if p == "/" {
		return nil
	}
	if strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	if p == "" || strings.HasSuffix(p, "/") {
		return ErrBadPath
	}
	for i := 0; i < len(p); i++ {
		if forbidden(p[i]) {
			return ErrBadPath
		}
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrBadPath
		}
	}
	return nil
}

// WindowsPath 把 `drive` + 斜杠路径拼成 `\\?\C:\...` 形式的 Windows 绝对路径。
func WindowsPath(drive byte, slashPath string) (string, error) {
	if _, err := ValidateDrive(string(drive)); err != nil {
		return "", err
	}
	if err := ValidateSlashPath(slashPath); err != nil {
		return "", err
	}
	clean := path.Clean(slashPath)
	if clean == "/" {
		return `\\?\` + string(drive) + `:\`, nil
	}
	return `\\?\` + string(drive) + `:\` + strings.ReplaceAll(clean[1:], "/", `\`), nil
}

// Ino 由路径合成稳定的伪 inode（FNV-1a，大小写不敏感）。
func Ino(drive byte, slashPath string) uint64 {
	h := fnv.New64a()
	var buf [2]byte
	buf[0] = drive
	if buf[0] >= 'a' && buf[0] <= 'z' {
		buf[0] -= 'a' - 'A'
	}
	buf[1] = ':'
	_, _ = h.Write(buf[:])
	for i := 0; i < len(slashPath); i++ {
		c := slashPath[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		_, _ = h.Write([]byte{c})
	}
	return h.Sum64()
}

// ParentSlashPath 返回父目录的斜杠路径（根目录的父目录仍是自身）。
func ParentSlashPath(p string) string {
	clean := path.Clean(p)
	if clean == "/" {
		return "/"
	}
	return path.Dir(clean)
}

// Win32 文件属性位（仅用到的几个）。
const (
	AttrReadOnly  uint32 = 0x00000001
	AttrDirectory uint32 = 0x00000010
	AttrReparse   uint32 = 0x00000400
)

// executableExts 是映射为 0755 的扩展名集合（小写比较）。
var executableExts = map[string]struct{}{
	".exe": {}, ".com": {}, ".bat": {}, ".cmd": {}, ".ps1": {}, ".sh": {}, ".bash": {},
}

// IsExecutableName 判断是否按可执行文件映射权限位。
func IsExecutableName(name string) bool {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 {
		return false
	}
	_, ok := executableExts[strings.ToLower(name[dot:])]
	return ok
}

// ModeFromAttrs 由 Win32 属性与文件名合成 POSIX mode（用于 readdir 条目）。
func ModeFromAttrs(attrs uint32, name string) uint32 {
	// reparse point 一律按符号链接上报（WSL 的 symlink 就是 LX_SYMLINK reparse point）。
	// 目录型 reparse point（junction）也归到这里，与 lstat 的语义一致。
	if attrs&AttrReparse != 0 {
		return proto.ModeLink | 0o777
	}
	if attrs&AttrDirectory != 0 {
		return proto.ModeDir | 0o755
	}
	perm := uint32(0o644)
	if IsExecutableName(name) {
		perm = 0o755
	}
	if attrs&AttrReadOnly != 0 {
		perm &^= 0o222
	}
	return proto.ModeReg | perm
}

// ModeFromFileInfo 由 os.FileInfo 合成 POSIX mode（用于 stat）。
func ModeFromFileInfo(isDir, isLink bool, name string, readOnly bool) uint32 {
	if isLink {
		return proto.ModeLink | 0o777
	}
	if isDir {
		return proto.ModeDir | 0o755
	}
	perm := uint32(0o644)
	if IsExecutableName(name) {
		perm = 0o755
	}
	if readOnly {
		perm &^= 0o222
	}
	return proto.ModeReg | perm
}
