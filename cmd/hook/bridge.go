//go:build linux && cgo

package main

/*
#cgo linux CFLAGS: -D_GNU_SOURCE -I${SRCDIR}
#cgo linux LDFLAGS: -ldl
#include <sys/types.h>
#include <sys/stat.h>
#include <fcntl.h>
#include <stdint.h>

// 这两个函数由 interpose.c 实现（不是 Go 导出），这里只声明给 Go 调用。
// 注意：不要把 csrc/hook.h 包含进来——它用 const char* 声明 Go 导出函数，
// 而 cgo 生成的 _cgo_export.h 用 char*，同一翻译单元里会冲突。
void dsh_fill_stat(struct stat *out, unsigned long long ino, unsigned long long dev,
                   unsigned mode, unsigned nlink, unsigned uid, unsigned gid,
                   long long size, long long blocks, long long blksize,
                   long long atime_s, long long atime_ns,
                   long long mtime_s, long long mtime_ns,
                   long long ctime_s, long long ctime_ns);
void dsh_fill_statx(struct statx *out, uint32_t mode, uint64_t ino, uint64_t dev,
                    unsigned nlink, unsigned uid, unsigned gid,
                    long long size, long long blocks,
                    long long atime_s, long long atime_ns,
                    long long mtime_s, long long mtime_ns,
                    long long ctime_s, long long ctime_ns);
// 由 interpose.c 实现：告诉 C 垫片 Go runtime 已经初始化完成。
void dsh_mark_ready(void);
*/
import "C"

// bridge.go 是唯一的 cgo 文件：只做参数/返回值转换，业务逻辑都在 core.go / shadow.go / ops.go。

import (
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

func main() {}

func init() {
	// Go 的包初始化发生在 runtime 就绪之后；这里回调 C 侧打开闸门作为双保险。
	C.dsh_mark_ready()
}

var (
	enabledOnce sync.Once
	enabled     bool
	shadowRoot  string
	devCacheMu  sync.Mutex
	devCache    = map[byte]uint64{}
)

func initState() {
	enabledOnce.Do(func() {
		cfg, err := loadConfig()
		if err == nil {
			enabled = true
			shadowRoot = cfg.shadowRoot
		}
	})
}

//export dsh_enabled
func dsh_enabled() C.int {
	if os.Getenv("DSH_SHIFT_STUB") == "1" {
		// 诊断用：只验证 cgo 调用链，不做任何 Go 初始化。
		return 1
	}
	initState()
	if enabled {
		return 1
	}
	return 0
}

//export dsh_shadow_root
func dsh_shadow_root(buf *C.char, n C.size_t) C.int {
	initState()
	if !enabled || buf == nil || n == 0 {
		return 0
	}
	copyCString(buf, n, shadowRoot)
	return 1
}

//export dsh_open
func dsh_open(path *C.char, flags C.int, mode C.uint32_t, outFD *C.int, outIsDir *C.int, outShadow *C.char, shadowLen C.size_t, outErr *C.int) C.int {
	opStart := time.Now()
	defer func() { addOp(opStart) }()

	initState()
	if !enabled {
		return 0
	}
	res, errno, handled := openPath(C.GoString(path), int32(flags), uint32(mode))
	if !handled {
		return 0
	}
	if errno != 0 {
		*outErr = C.int(errno)
		*outFD = -1
		return 1
	}
	*outErr = 0
	if res.IsDir {
		*outIsDir = 1
		*outFD = -1
		copyCString(outShadow, shadowLen, res.Shadow)
		return 1
	}
	*outIsDir = 0
	*outFD = C.int(res.FD)
	return 1
}

//export dsh_close
func dsh_close(fd C.int, outErr *C.int) C.int {
	initState()
	if !enabled || !table.has(int(fd)) {
		return 0
	}
	*outErr = C.int(closeFD(int(fd)))
	return 1
}

//export dsh_dup
func dsh_dup(oldfd C.int, newfd C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	if dupFD(int(oldfd), int(newfd)) {
		return 1
	}
	return 0
}

//export dsh_fstat
func dsh_fstat(fd C.int, out *C.struct_stat, outErr *C.int) C.int {
	opStart := time.Now()
	defer func() { addOp(opStart) }()

	initState()
	if !enabled {
		return 0
	}
	st, ok := fstatFD(int(fd))
	if !ok {
		return 0
	}
	fillStat(out, st.Stat, devCacheFor(st.Drive))
	*outErr = 0
	return 1
}

//export dsh_stat
func dsh_stat(path *C.char, follow C.int, out *C.struct_stat, outErr *C.int) C.int {
	opStart := time.Now()
	defer func() { addOp(opStart) }()

	initState()
	if !enabled {
		return 0
	}
	p := C.GoString(path)
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 {
		// 连不上 Server（ErrnoTransport）时回落到真实 libc/9P：
		// 宁可慢，不可错 —— 绝不能让 stat 直接失败。
		if isTransport(errno) {
			return 0
		}
		*outErr = C.int(errno)
		return 1
	}
	if st.IsLink && follow != 0 {
		// 软链目标需要由真实 9P 解析；Windows 侧很少出现，直接回落保证正确。
		return 0
	}
	fillStat(out, st, devCacheFor(drive))
	*outErr = 0
	return 1
}

//export dsh_statx
func dsh_statx(path *C.char, follow C.int, out *C.struct_statx, outErr *C.int) C.int {
	opStart := time.Now()
	defer func() { addOp(opStart) }()

	initState()
	if !enabled {
		return 0
	}
	p := C.GoString(path)
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return 0
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 {
		// 同 dsh_stat：传输层失败一律回落真实 libc。
		if isTransport(errno) {
			return 0
		}
		*outErr = C.int(errno)
		return 1
	}
	if st.IsLink && follow != 0 {
		return 0
	}
	fillStatx(out, st, devCacheFor(drive))
	*outErr = 0
	return 1
}

//export dsh_access
func dsh_access(path *C.char, mode C.int, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := accessPath(C.GoString(path), int32(mode))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_opendir
func dsh_opendir(path *C.char, outShadow *C.char, shadowLen C.size_t, outErr *C.int) C.int {
	opStart := time.Now()
	defer func() { addOp(opStart) }()

	initState()
	if !enabled {
		return 0
	}
	shadow, errno, handled := openDirPath(C.GoString(path))
	if !handled {
		return 0
	}
	if errno != 0 {
		*outErr = C.int(errno)
		return 1
	}
	copyCString(outShadow, shadowLen, shadow)
	*outErr = 0
	return 1
}

//export dsh_symlink
func dsh_symlink(target *C.char, linkPath *C.char, outErr *C.int) C.int {
	initState()
	if !enabled || target == nil || linkPath == nil {
		return 0
	}
	errno, handled := symlinkPath(C.GoString(target), C.GoString(linkPath))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_mkdir
func dsh_mkdir(path *C.char, mode C.uint32_t, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := mkdirPath(C.GoString(path), uint32(mode))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_rmdir
func dsh_rmdir(path *C.char, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := rmdirPath(C.GoString(path))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_unlink
func dsh_unlink(path *C.char, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := unlinkPath(C.GoString(path))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_rename
func dsh_rename(from *C.char, to *C.char, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := renamePath(C.GoString(from), C.GoString(to))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_truncate
func dsh_truncate(path *C.char, size C.int64_t, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	errno, handled := truncatePath(C.GoString(path), int64(size))
	if !handled {
		return 0
	}
	*outErr = C.int(errno)
	return 1
}

//export dsh_fsync
func dsh_fsync(fd C.int, outErr *C.int) C.int {
	initState()
	if !enabled {
		return 0
	}
	if !table.has(int(fd)) {
		return 0
	}
	*outErr = C.int(syncFD(int(fd)))
	return 1
}

//export dsh_inotify_add
func dsh_inotify_add(fd C.int, path *C.char, mask C.uint32_t) C.int {
	if path == nil {
		return -1
	}
	return C.int(inotifyAddWatch(int(fd), C.GoString(path), uint32(mask)))
}

//export dsh_inotify_rm
func dsh_inotify_rm(fd C.int, wd C.int) C.int {
	return C.int(inotifyRmWatch(int(fd), int(wd)))
}

//export dsh_stats
func dsh_stats(buf *C.char, n C.size_t) C.int {
	if buf == nil || n == 0 {
		return 0
	}
	h, m, f, r, rok := Stats()
	_, rns, oc, ons := Timings()
	ch, cm := ContentStats()
	ia, ie := InotifyStats()
	line := "hits=" + itoa64(h) + " misses=" + itoa64(m) + " fallbacks=" + itoa64(f) + " rpc=" + itoa64(r) +
		" rpcok=" + itoa64(rok) +
		" rpc_ms=" + ftoaMs(rns) + " op=" + itoa64(oc) + " op_ms=" + ftoaMs(ons) +
		" chit=" + itoa64(ch) + " cmiss=" + itoa64(cm) +
		" iwatch=" + itoa64(ia) + " ievent=" + itoa64(ie)
	for _, row := range TopRPC(5) {
		line += " | " + row.Op + "=" + itoa64(row.Calls) + "/" + itoa64(row.Ms) + "ms"
	}
	copyCString(buf, n, line)
	return 1
}

// ftoaMs 把纳秒转成毫秒（保留一位小数），不引入 fmt 依赖以外的分配。
func ftoaMs(ns int64) string {
	whole := ns / 1_000_000
	frac := (ns % 1_000_000) / 100_000
	return itoa64(whole) + "." + itoa64(frac)
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func copyCString(dst *C.char, dstLen C.size_t, s string) {
	if dst == nil || dstLen == 0 {
		return
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(dst)), int(dstLen))
	n := len(s)
	if n > len(buf)-1 {
		n = len(buf) - 1
	}
	copy(buf[:n], s)
	buf[n] = 0
}

func fillStat(out *C.struct_stat, st proto.Stat, dev uint64) {
	if out == nil {
		return
	}
	nlink := C.uint(1)
	if st.IsDir {
		nlink = 2
	}
	blocks := (st.Size + 511) / 512
	C.dsh_fill_stat(out,
		C.ulonglong(st.Ino), C.ulonglong(dev), C.uint(st.Mode), C.uint(nlink),
		C.uint(os.Getuid()), C.uint(os.Getgid()),
		C.longlong(st.Size), C.longlong(blocks), C.longlong(4096),
		C.longlong(st.AtimeNs/1_000_000_000), C.longlong(st.AtimeNs%1_000_000_000),
		C.longlong(st.MtimeNs/1_000_000_000), C.longlong(st.MtimeNs%1_000_000_000),
		C.longlong(st.CtimeNs/1_000_000_000), C.longlong(st.CtimeNs%1_000_000_000),
	)
}

func fillStatx(out *C.struct_statx, st proto.Stat, dev uint64) {
	if out == nil {
		return
	}
	nlink := C.uint(1)
	if st.IsDir {
		nlink = 2
	}
	blocks := (st.Size + 511) / 512
	C.dsh_fill_statx(out,
		C.uint32_t(st.Mode), C.uint64_t(st.Ino), C.uint64_t(dev), C.uint(nlink),
		C.uint(os.Getuid()), C.uint(os.Getgid()),
		C.longlong(st.Size), C.longlong(blocks),
		C.longlong(st.AtimeNs/1_000_000_000), C.longlong(st.AtimeNs%1_000_000_000),
		C.longlong(st.MtimeNs/1_000_000_000), C.longlong(st.MtimeNs%1_000_000_000),
		C.longlong(st.CtimeNs/1_000_000_000), C.longlong(st.CtimeNs%1_000_000_000),
	)
}

// devCacheFor 查询（并缓存）某个盘挂载点的真实 st_dev。
func devCacheFor(drive byte) uint64 {
	devCacheMu.Lock()
	defer devCacheMu.Unlock()
	if dev, ok := devCache[drive]; ok {
		return dev
	}
	var st syscall.Stat_t
	path := "/mnt/" + string(drive)
	if err := syscall.Stat(path, &st); err != nil {
		devCache[drive] = 0
		return 0
	}
	devCache[drive] = st.Dev
	return st.Dev
}
