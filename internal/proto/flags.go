package proto

// Linux 侧 open(2) 标志位（amd64，与 libc 数值一致）。
// 两端共用：Hook 直接把 libc 传入的 int 转成这个集合，Server 负责解释。
const (
	O_RDONLY    = 0
	O_WRONLY    = 1
	O_RDWR      = 2
	O_ACCMODE   = 3
	O_CREAT     = 0o100
	O_EXCL      = 0o200
	O_NOCTTY    = 0o400
	O_TRUNC     = 0o1000
	O_APPEND    = 0o2000
	O_NONBLOCK  = 0o4000
	O_DSYNC     = 0o10000
	O_ASYNC     = 0o20000
	O_DIRECT    = 0o40000
	O_LARGEFILE = 0o100000
	O_DIRECTORY = 0o200000
	O_NOFOLLOW  = 0o400000
	O_NOATIME   = 0o1000000
	O_CLOEXEC   = 0o2000000
	O_PATH      = 0o10000000
	O_TMPFILE   = 0o20000000
)

// Writable 判断 flags 是否可写。
func Writable(flags int32) bool {
	acc := flags & O_ACCMODE
	return acc == O_WRONLY || acc == O_RDWR
}

// Truncates 判断 flags 是否带 O_TRUNC。
func Truncates(flags int32) bool { return flags&O_TRUNC != 0 }

// Creates 判断 flags 是否带 O_CREAT。
func Creates(flags int32) bool { return flags&O_CREAT != 0 }

// Appends 判断 flags 是否带 O_APPEND。
func Appends(flags int32) bool { return flags&O_APPEND != 0 }

// IsDirOnly 判断是否只允许打开目录（O_DIRECTORY）。
func IsDirOnly(flags int32) bool { return flags&O_DIRECTORY != 0 }

// IsPathOnly 判断是否 O_PATH（只取路径，不读内容）。
func IsPathOnly(flags int32) bool { return flags&O_PATH != 0 }

// NoFollow 判断是否 O_NOFOLLOW。
func NoFollow(flags int32) bool { return flags&O_NOFOLLOW != 0 }

// CloseOnExec 判断是否 O_CLOEXEC。
func CloseOnExec(flags int32) bool { return flags&O_CLOEXEC != 0 }
