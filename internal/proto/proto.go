// Package proto 定义 Windows Server 与 WSL 侧 hook 之间共享的协议类型与线格式。
//
// 线格式有两套，服务端同时支持：
//   - JSON：给人看、给脚本用、给 doctor 用；
//   - KV：`application/x-dsh-kv`，响应为 `key=value\n` 行，请求体为表单。
//     WSL 侧 hook 用这一套，避免在 C/Go 边界解析 JSON 的额外开销与复杂度。
//
// readdir 的 KV 响应是"条目流"：
//
//	d\t<nameLen>\t<mode>\t<size>\t<mtimeNs>\t<ino>\t<name>
//	...
//	end=1
package proto

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 协议版本。两端必须一致，否则 Doctor 报错。
const Version = 1

// ContentKV 是 WSL hook 请求的 KV 响应内容类型。
const ContentKV = "application/x-dsh-kv"

// HeaderToken 是鉴权头。
const HeaderToken = "X-DSH-Token"

// Errno 采用 Linux 侧数值，Hook 直接把它写入 errno。
//
// 这里用类型别名而不是独立类型：WSL 侧 hook 的返回值到处是 int32（C 的 errno），
// 别名可以省掉大量显式转换，同时保留可读的常量名。
type Errno = int32

// Linux errno 子集（与 WSL 侧一致）。
const (
	ErrnoNone        Errno = 0
	ErrnoPerm        Errno = 1
	ErrnoNoEnt       Errno = 2
	ErrnoIO          Errno = 5
	ErrnoBadF        Errno = 9
	ErrnoAgain       Errno = 11
	ErrnoAcces       Errno = 13
	ErrnoBusy        Errno = 16
	ErrnoExist       Errno = 17
	ErrnoXDev        Errno = 18
	ErrnoNotDir      Errno = 20
	ErrnoIsDir       Errno = 21
	ErrnoInval       Errno = 22
	ErrnoTooMany     Errno = 23
	ErrnoNoSpc       Errno = 28
	ErrnoRoFS        Errno = 30
	ErrnoNameTooLong Errno = 36
	ErrnoNoTEmpty    Errno = 39
	ErrnoLoop        Errno = 40
	ErrnoNoSys       Errno = 38
	ErrnoNotSup      Errno = 95
	ErrnoTimeout     Errno = 110
	ErrnoConnRefused Errno = 111
	ErrnoStale       Errno = 116
	// ErrnoTransport 是 hook 内部哨兵：表示“连不上 Server / 协议出错”，
	// 与业务 errno 区分开，调用方必须回落真实 libc 而不是把错误抛给程序。
	ErrnoTransport Errno = 1000
)

// Error 是服务端返回的业务错误。
type Error struct {
	Errno Errno  `json:"errno"`
	Msg   string `json:"msg,omitempty"`
}

func (e *Error) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("errno %d", e.Errno)
	}
	return fmt.Sprintf("errno %d: %s", e.Errno, e.Msg)
}

// NewError 构造一个业务错误。
func NewError(errno Errno, format string, args ...any) *Error {
	return &Error{Errno: errno, Msg: fmt.Sprintf(format, args...)}
}

// Stat 是跨端统一的元数据表示。
type Stat struct {
	Mode    uint32 `json:"mode"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	AtimeNs int64  `json:"atime_ns"`
	CtimeNs int64  `json:"ctime_ns"`
	Ino     uint64 `json:"ino"`
	IsDir   bool   `json:"is_dir"`
	IsLink  bool   `json:"is_link"`
}

// DirEntry 是 readdir 的单个条目（已带元数据，避免逐条 stat）。
type DirEntry struct {
	Name    string `json:"name"`
	Mode    uint32 `json:"mode"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	Ino     uint64 `json:"ino"`
}

// Stat 由条目转换而来（目录条目的 atime/ctime 用 mtime 占位）。
func (e DirEntry) Stat() Stat {
	return Stat{
		Mode:    e.Mode,
		Size:    e.Size,
		MtimeNs: e.MtimeNs,
		AtimeNs: e.MtimeNs,
		CtimeNs: e.MtimeNs,
		Ino:     e.Ino,
		IsDir:   e.Mode&uint32(ModeDir) != 0,
	}
}

// POSIX 文件类型位。
const (
	ModeDir  uint32 = 0o040000
	ModeReg  uint32 = 0o100000
	ModeLink uint32 = 0o120000
)

// IsDirMode 判断 POSIX mode 是否目录。
func IsDirMode(mode uint32) bool { return mode&0o170000 == ModeDir }

// IsLinkMode 判断 POSIX mode 是否符号链接。
func IsLinkMode(mode uint32) bool { return mode&0o170000 == ModeLink }

// EncodeStatKV 把 Stat 编码为 KV 行。
func EncodeStatKV(s Stat) []byte {
	var b strings.Builder
	b.Grow(160)
	b.WriteString("ok=1\n")
	writeUint(&b, "mode", uint64(s.Mode))
	writeInt(&b, "size", s.Size)
	writeInt(&b, "mtime_ns", s.MtimeNs)
	writeInt(&b, "atime_ns", s.AtimeNs)
	writeInt(&b, "ctime_ns", s.CtimeNs)
	writeUint(&b, "ino", s.Ino)
	writeBool(&b, "is_dir", s.IsDir)
	writeBool(&b, "is_link", s.IsLink)
	return []byte(b.String())
}

// EncodeErrorKV 把错误编码为 KV 行。
func EncodeErrorKV(e *Error) []byte {
	var b strings.Builder
	b.WriteString("ok=0\n")
	writeUint(&b, "errno", uint64(e.Errno))
	b.WriteString("msg=")
	b.WriteString(sanitizeValue(e.Msg))
	b.WriteByte('\n')
	return []byte(b.String())
}

// EncodeKV 编码若干键值对（值中的换行会被转义为空格）。
func EncodeKV(pairs ...any) []byte {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		key, _ := pairs[i].(string)
		val := fmt.Sprint(pairs[i+1])
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(sanitizeValue(val))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// EncodeEntriesKV 编码目录条目流。
func EncodeEntriesKV(entries []DirEntry) []byte {
	var b strings.Builder
	b.Grow(len(entries) * 64)
	for _, e := range entries {
		b.WriteString("d\t")
		b.WriteString(strconv.Itoa(len(e.Name)))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatUint(uint64(e.Mode), 10))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatInt(e.Size, 10))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatInt(e.MtimeNs, 10))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatUint(e.Ino, 10))
		b.WriteByte('\t')
		b.WriteString(e.Name)
		b.WriteByte('\n')
	}
	b.WriteString("end=1\n")
	return []byte(b.String())
}

func writeUint(b *strings.Builder, key string, v uint64) {
	b.WriteString(key)
	b.WriteByte('=')
	b.WriteString(strconv.FormatUint(v, 10))
	b.WriteByte('\n')
}

func writeInt(b *strings.Builder, key string, v int64) {
	b.WriteString(key)
	b.WriteByte('=')
	b.WriteString(strconv.FormatInt(v, 10))
	b.WriteByte('\n')
}

func writeBool(b *strings.Builder, key string, v bool) {
	b.WriteString(key)
	b.WriteByte('=')
	if v {
		b.WriteString("1\n")
	} else {
		b.WriteString("0\n")
	}
}

// sanitizeValue 防止值里出现换行而破坏行协议（路径/消息中可能出现）。
func sanitizeValue(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// KV 是解析后的键值集合。
type KV map[string]string

// ErrMalformed 表示 KV 响应格式错误。
var ErrMalformed = errors.New("malformed kv response")

// ParseKV 解析 `key=value` 行集合，忽略空行。
func ParseKV(data []byte) (KV, error) {
	kv := make(KV, 8)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		i := strings.IndexByte(line, '=')
		if i <= 0 {
			return nil, fmt.Errorf("%w: %q", ErrMalformed, line)
		}
		kv[line[:i]] = line[i+1:]
	}
	return kv, nil
}

// Int 读取 int64 字段。
func (kv KV) Int(key string) (int64, error) {
	raw, ok := kv[key]
	if !ok {
		return 0, fmt.Errorf("%w: missing %s", ErrMalformed, key)
	}
	return strconv.ParseInt(raw, 10, 64)
}

// Uint 读取 uint64 字段。
func (kv KV) Uint(key string) (uint64, error) {
	raw, ok := kv[key]
	if !ok {
		return 0, fmt.Errorf("%w: missing %s", ErrMalformed, key)
	}
	return strconv.ParseUint(raw, 10, 64)
}

// Bool 读取 bool 字段（"1"/"0"）。
func (kv KV) Bool(key string) (bool, error) {
	v, err := kv.Uint(key)
	return v != 0, err
}

// Str 读取字符串字段。
func (kv KV) Str(key string) (string, error) {
	raw, ok := kv[key]
	if !ok {
		return "", fmt.Errorf("%w: missing %s", ErrMalformed, key)
	}
	return raw, nil
}

// ErrnoOf 读取 errno 并返回业务错误；ok=1 时返回 nil。
func (kv KV) ErrnoOf() error {
	ok, _ := kv.Bool("ok")
	if ok {
		return nil
	}
	code, _ := kv.Uint("errno")
	msg := kv["msg"]
	return &Error{Errno: Errno(code), Msg: msg}
}

// DecodeStat 解析 KV 形式的 Stat。
func DecodeStat(kv KV) (Stat, error) {
	var s Stat
	mode, err := kv.Uint("mode")
	if err != nil {
		return s, err
	}
	s.Mode = uint32(mode)
	if s.Size, err = kv.Int("size"); err != nil {
		return s, err
	}
	if s.MtimeNs, err = kv.Int("mtime_ns"); err != nil {
		return s, err
	}
	s.AtimeNs, _ = kv.Int("atime_ns")
	s.CtimeNs, _ = kv.Int("ctime_ns")
	s.Ino, _ = kv.Uint("ino")
	s.IsDir, _ = kv.Bool("is_dir")
	s.IsLink, _ = kv.Bool("is_link")
	return s, nil
}

// DecodeEntries 解析条目流。
func DecodeEntries(data []byte) ([]DirEntry, error) {
	lines := strings.Split(string(data), "\n")
	entries := make([]DirEntry, 0, len(lines))
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, "end=") {
			continue
		}
		if !strings.HasPrefix(line, "d\t") {
			return nil, fmt.Errorf("%w: unexpected entry line %q", ErrMalformed, line)
		}
		rest := line[2:]
		// 6 段：nameLen mode size mtime ino name
		fields := strings.SplitN(rest, "\t", 6)
		if len(fields) != 6 {
			return nil, fmt.Errorf("%w: bad entry %q", ErrMalformed, line)
		}
		nameLen, err := strconv.Atoi(fields[0])
		if err != nil || nameLen < 0 || nameLen != len(fields[5]) {
			return nil, fmt.Errorf("%w: bad name length %q", ErrMalformed, line)
		}
		mode, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("%w: bad mode %q", ErrMalformed, line)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: bad size %q", ErrMalformed, line)
		}
		mtime, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: bad mtime %q", ErrMalformed, line)
		}
		ino, err := strconv.ParseUint(fields[4], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: bad ino %q", ErrMalformed, line)
		}
		entries = append(entries, DirEntry{
			Name:    fields[5],
			Mode:    uint32(mode),
			Size:    size,
			MtimeNs: mtime,
			Ino:     ino,
		})
	}
	return entries, nil
}
