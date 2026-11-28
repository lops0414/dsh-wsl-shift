//go:build linux

package main

// core.go 是 libdshhook.so 的业务核心：路径解析、HTTP RPC、fd 表、memfd 物化、
// 元数据缓存与影子目录维护。它不包含任何 cgo 类型，便于在 WSL 内单测。

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

const (
	defaultThreshold = int64(4 << 20)   // 4 MiB
	defaultCap       = int64(512 << 20) // 512 MiB per process
	defaultTTL       = 250 * time.Millisecond
	dirTTLDefault    = 250 * time.Millisecond
	listTTLDefault   = 10 * time.Second
)

// config 来自环境变量（由插件注入）。
type config struct {
	endpoint   string
	token      string
	shadowRoot string
	threshold  int64
	capBytes   int64
	ttl        time.Duration
	dirTTL     time.Duration
	listTTL    time.Duration
	debug      bool
}

var (
	cfgOnce sync.Once
	cfg     config
	cfgErr  error
)

func loadConfig() (config, error) {
	cfgOnce.Do(func() {
		cfg = config{
			endpoint:   os.Getenv("DSH_SHIFT_ENDPOINT"),
			token:      os.Getenv("DSH_SHIFT_TOKEN"),
			shadowRoot: os.Getenv("DSH_SHIFT_SHADOW"),
			threshold:  envInt64("DSH_SHIFT_THRESHOLD", defaultThreshold),
			capBytes:   envInt64("DSH_SHIFT_MEMFD_CAP", defaultCap),
			ttl:        envMillis("DSH_SHIFT_CACHE_TTL", defaultTTL),
			dirTTL:     envMillis("DSH_SHIFT_DIR_TTL", dirTTLDefault),
			listTTL:    envMillis("DSH_SHIFT_LIST_TTL", listTTLDefault),
			debug:      os.Getenv("DSH_SHIFT_DEBUG") == "1",
		}
		if cfg.shadowRoot == "" {
			home := os.Getenv("HOME")
			if home == "" {
				home = "/root"
			}
			cfg.shadowRoot = filepath.Join(home, ".dsh-wsl-shift", "shadow")
		}
		if cfg.endpoint == "" || cfg.token == "" {
			// 回退到配置文件，便于没有环境变量的进程（如语言服务器）也能工作。
			if ep, tok, err := readConfigFile(); err == nil {
				cfg.endpoint, cfg.token = ep, tok
			}
		}
		if cfg.endpoint == "" || cfg.token == "" {
			cfgErr = errors.New("dsh-wsl-shift: hook disabled (no endpoint/token)")
		}
		if cfg.debug {
			logf("config: endpoint=%s shadow=%s threshold=%d cap=%d ttl=%s",
				cfg.endpoint, cfg.shadowRoot, cfg.threshold, cfg.capBytes, cfg.ttl)
		}
	})
	return cfg, cfgErr
}

func envInt64(name string, def int64) int64 {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func envMillis(name string, def time.Duration) time.Duration {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			return time.Duration(v) * time.Millisecond
		}
	}
	return def
}

type fileConfig struct {
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
}

func readConfigFile() (string, string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		return "", "", errors.New("no HOME")
	}
	data, err := os.ReadFile(filepath.Join(home, ".dsh-wsl-shift", "config.json"))
	if err != nil {
		return "", "", err
	}
	var fc fileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return "", "", err
	}
	return fc.Endpoint, fc.Token, nil
}

// ---- 日志与统计 ----

var (
	logOnce   sync.Once
	statMu    sync.Mutex
	hits      int64
	misses    int64
	fallbacks int64
	rpcCalls  int64
)

func logf(format string, args ...any) {
	logOnce.Do(func() {})
	fmt.Fprintf(os.Stderr, "[dsh-wsl-shift] "+format+"\n", args...)
}

func bump(p *int64) {
	statMu.Lock()
	*p++
	statMu.Unlock()
}

// Stats 返回计数快照，供 atexit 输出。
func Stats() (hitsN, missesN, fallbacksN, rpcN int64) {
	statMu.Lock()
	defer statMu.Unlock()
	return hits, misses, fallbacks, rpcCalls
}

// ---- HTTP RPC ----

var httpClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	},
	Timeout: 15 * time.Second,
}

// rpc 发起一次 KV 协议请求。
func rpc(op string, form url.Values) (proto.KV, int32) {
	bump(&rpcCalls)
	req, err := http.NewRequest(http.MethodPost, cfg.endpoint+"/rpc/"+op, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, proto.ErrnoInval
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(proto.HeaderToken, cfg.token)
	req.Header.Set("Accept", proto.ContentKV)
	resp, err := httpClient.Do(req)
	if err != nil {
		if cfg.debug {
			logf("rpc %s: %v", op, err)
		}
		return nil, proto.ErrnoTransport
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, proto.ErrnoTransport
	}
	kv, perr := proto.ParseKV(body)
	if perr != nil {
		return nil, proto.ErrnoTransport
	}
	if e := kv.ErrnoOf(); e != nil {
		var pe *proto.Error
		if errors.As(e, &pe) {
			if cfg.debug {
				logf("rpc %s failed: errno=%d msg=%s", op, pe.Errno, pe.Msg)
			}
			return kv, int32(pe.Errno)
		}
		return kv, proto.ErrnoTransport
	}
	return kv, 0
}

// rpcRaw 用于需要二进制/条目流响应的 read、readdir。
//
// Accept 仍然声明 KV：/rpc/read 直接回二进制（服务端不看 Accept），
// /rpc/readdir 则需要 KV 条目流而不是 JSON。
func rpcRaw(op string, form url.Values) ([]byte, int32) {
	bump(&rpcCalls)
	req, err := http.NewRequest(http.MethodPost, cfg.endpoint+"/rpc/"+op, nil)
	if err != nil {
		return nil, proto.ErrnoInval
	}
	q := req.URL.Query()
	for k, v := range form {
		if len(v) > 0 {
			q.Set(k, v[0])
		}
	}
	req.URL.RawQuery = q.Encode()
	req.Header.Set(proto.HeaderToken, cfg.token)
	req.Header.Set("Accept", proto.ContentKV)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, proto.ErrnoTransport
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if kv, perr := proto.ParseKV(body); perr == nil {
			if e := kv.ErrnoOf(); e != nil {
				var pe *proto.Error
				if errors.As(e, &pe) {
					return nil, int32(pe.Errno)
				}
			}
		}
		if cfg.debug {
			logf("rpc %s status=%d body=%q", op, resp.StatusCode, truncate(body, 200))
		}
		return nil, proto.ErrnoTransport
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if cfg.debug {
			logf("rpc %s read body: %v", op, err)
		}
		return nil, proto.ErrnoTransport
	}
	return body, 0
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// rpcWrite 发送二进制写请求。
func rpcWrite(handle uint64, offset int64, data []byte, truncate bool) int32 {
	bump(&rpcCalls)
	q := url.Values{}
	q.Set("handle", strconv.FormatUint(handle, 16))
	q.Set("offset", strconv.FormatInt(offset, 10))
	if truncate {
		q.Set("truncate", "1")
	}
	req, err := http.NewRequest(http.MethodPost, cfg.endpoint+"/rpc/write?"+q.Encode(), bytes.NewReader(data))
	if err != nil {
		return proto.ErrnoInval
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(proto.HeaderToken, cfg.token)
	req.Header.Set("Accept", proto.ContentKV)
	resp, err := httpClient.Do(req)
	if err != nil {
		return proto.ErrnoTransport
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	kv, perr := proto.ParseKV(body)
	if perr != nil {
		return proto.ErrnoTransport
	}
	if e := kv.ErrnoOf(); e != nil {
		var pe *proto.Error
		if errors.As(e, &pe) {
			return int32(pe.Errno)
		}
		return proto.ErrnoTransport
	}
	return 0
}

// ---- 路径解析 ----

// parseMountPath 把 /mnt/<letter>/<rest> 拆成盘符与小写无关的盘内路径。
func parseMountPath(p string) (byte, string, bool) {
	if len(p) < 5 || !strings.HasPrefix(p, "/mnt/") {
		return 0, "", false
	}
	if len(p) == 5 {
		return 0, "", false
	}
	c := p[5]
	if c >= 'A' && c <= 'Z' {
		c += 'a' - 'A'
	}
	if c < 'a' || c > 'z' {
		return 0, "", false
	}
	rest := p[6:]
	if rest == "" {
		return c, "/", true
	}
	if rest[0] != '/' {
		return 0, "", false
	}
	return c, rest, true
}

func cacheKey(drive byte, slash string) string {
	return string(drive) + ":" + slash
}

// isTransport 表示「没连上 Server / 协议坏了」，调用方必须回落真实 libc。
func isTransport(errno int32) bool { return errno == proto.ErrnoTransport }

// ---- stat 缓存 ----

type statCacheItem struct {
	st  proto.Stat
	exp int64
}

var (
	statMu2   sync.RWMutex
	statCache = make(map[string]statCacheItem, 4096)
)

func nowNano() int64 { return time.Now().UnixNano() }

func cachedStat(key string) (proto.Stat, bool) {
	statMu2.RLock()
	item, ok := statCache[key]
	statMu2.RUnlock()
	if !ok || item.exp <= nowNano() {
		bump(&misses)
		return proto.Stat{}, false
	}
	bump(&hits)
	return item.st, true
}

func putStat(key string, st proto.Stat) {
	if cfg.ttl <= 0 {
		return
	}
	statMu2.Lock()
	if len(statCache) > 1<<18 {
		statCache = make(map[string]statCacheItem, 4096)
	}
	statCache[key] = statCacheItem{st: st, exp: nowNano() + int64(cfg.ttl)}
	statMu2.Unlock()
}

// putStatFromListing 写入“目录清单派生”的元数据。
// 这类条目来自一次 readdir 的批量结果，天然带全目录的元数据，TTL 可以长得多：
// 它让 ls -l / find / git status 的逐个 stat 全部命中本地。
func putStatFromListing(key string, st proto.Stat) {
	if cfg.listTTL <= 0 {
		return
	}
	statMu2.Lock()
	if len(statCache) > 1<<18 {
		statCache = make(map[string]statCacheItem, 4096)
	}
	statCache[key] = statCacheItem{st: st, exp: nowNano() + int64(cfg.listTTL)}
	statMu2.Unlock()
}

// primed 记录每个目录最近一次“批量拉取元数据”的时间，避免重复 RPC。
var (
	primedMu sync.Mutex
	primed   = make(map[string]int64, 256)
)

// primeParentStats 拉取父目录清单，把同目录所有条目的元数据灌进缓存。
// 这是“逐个 stat 变成一次 readdir”的关键路径。
func primeParentStats(drive byte, slash string) {
	parent := parentSlash(slash)
	if parent == slash {
		return
	}
	key := cacheKey(drive, parent)
	primedMu.Lock()
	last := primed[key]
	primedMu.Unlock()
	if cfg.listTTL > 0 && nowNano()-last < int64(cfg.listTTL) {
		return
	}
	entries, errno := readdirRemote(drive, parent)
	if errno != 0 {
		return
	}
	for _, e := range entries {
		putStatFromListing(cacheKey(drive, joinRemote(parent, e.Name)), e.Stat())
	}
	primedMu.Lock()
	primed[key] = nowNano()
	primedMu.Unlock()
}

func invalidateStat(drive byte, slash string) {
	statMu2.Lock()
	delete(statCache, cacheKey(drive, slash))
	delete(statCache, cacheKey(drive, parentSlash(slash)))
	statMu2.Unlock()
	dirMu.Lock()
	delete(dirRefreshed, cacheKey(drive, slash))
	dirMu.Unlock()
	primedMu.Lock()
	delete(primed, cacheKey(drive, parentSlash(slash)))
	delete(primed, cacheKey(drive, slash))
	primedMu.Unlock()
}

func parentSlash(p string) string {
	if p == "/" || p == "" {
		return "/"
	}
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// statRemote 返回远端元数据（带进程内 TTL 缓存）。
func statRemote(drive byte, slash string) (proto.Stat, int32) {
	key := cacheKey(drive, slash)
	if st, ok := cachedStat(key); ok {
		return st, 0
	}
	// 单个 stat 未命中时，先尝试用一次 readdir 把整目录的元数据拿回来：
	// 后续同目录的 N 次 stat 就都变成内存命中（ls -l / find / git status 的主路径）。
	primeParentStats(drive, slash)
	if st, ok := cachedStat(key); ok {
		return st, 0
	}
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	kv, errno := rpc("stat", form)
	if errno != 0 {
		if cfg.debug {
			logf("stat %c:%s failed errno=%d", drive, slash, errno)
		}
		return proto.Stat{}, errno
	}
	st, err := proto.DecodeStat(kv)
	if err != nil {
		if cfg.debug {
			logf("stat %c:%s decode failed: %v", drive, slash, err)
		}
		return proto.Stat{}, proto.ErrnoIO
	}
	putStat(key, st)
	return st, 0
}

// ---- fd 表 ----

type fileObj struct {
	handle    uint64
	drive     byte
	slashPath string
	writable  bool
	origSize  int64
	origMtim  int64
	mode      uint32
	ino       uint64
	mtime     int64
	refs      int
	bytes     int64
	closed    bool
}

type fdTable struct {
	mu    sync.Mutex
	fds   map[int]*fileObj
	total int64
}

var table = &fdTable{fds: make(map[int]*fileObj, 64)}

func (t *fdTable) add(fd int, obj *fileObj) {
	t.mu.Lock()
	t.fds[fd] = obj
	obj.refs++
	t.total += obj.bytes
	t.mu.Unlock()
}

func (t *fdTable) get(fd int) (*fileObj, bool) {
	t.mu.Lock()
	obj, ok := t.fds[fd]
	t.mu.Unlock()
	return obj, ok
}

// take 取出并移除 fd 对应的对象；返回的对象仍需调用方处理引用计数。
func (t *fdTable) take(fd int) (*fileObj, bool) {
	t.mu.Lock()
	obj, ok := t.fds[fd]
	if ok {
		delete(t.fds, fd)
		obj.refs--
		if obj.refs <= 0 {
			t.total -= obj.bytes
			obj.closed = true
		}
	}
	t.mu.Unlock()
	return obj, ok
}

func (t *fdTable) dup(oldfd, newfd int) bool {
	t.mu.Lock()
	obj, ok := t.fds[oldfd]
	if ok {
		t.fds[newfd] = obj
		obj.refs++
	}
	t.mu.Unlock()
	return ok
}

func (t *fdTable) has(fd int) bool {
	t.mu.Lock()
	_, ok := t.fds[fd]
	t.mu.Unlock()
	return ok
}

func (t *fdTable) currentBytes() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.total
}

// ---- open / close ----

// openResult 是 open 命中后的结果。
type openResult struct {
	FD     int
	IsDir  bool
	Shadow string
}

// openPath 处理一次 open。handled=false 表示调用方必须回落到真实 libc。
func openPath(p string, flags int32, mode uint32) (openResult, int32, bool) {
	drive, slash, ok := parseMountPath(p)
	if !ok {
		return openResult{}, 0, false
	}
	if proto.IsPathOnly(flags) {
		return openResult{}, 0, false
	}

	st, errno := statRemote(drive, slash)
	exists := errno == 0
	if errno != 0 && errno != int32(proto.ErrnoNoEnt) {
		bump(&fallbacks)
		return openResult{}, 0, false
	}

	if exists && st.IsDir {
		if proto.Writable(flags) || proto.Truncates(flags) {
			return openResult{}, int32(proto.ErrnoIsDir), true
		}
		shadow, serr := ensureShadowDir(drive, slash)
		if serr != nil {
			bump(&fallbacks)
			return openResult{}, 0, false
		}
		return openResult{IsDir: true, Shadow: shadow}, 0, true
	}

	if !exists && !proto.Creates(flags) {
		return openResult{}, int32(proto.ErrnoNoEnt), true
	}

	// 大文件直接交给真实 9P fd：保证 mmap/顺序读语义完全正确。
	if exists && !proto.Creates(flags) && !proto.Truncates(flags) && st.Size > cfg.threshold {
		return passthroughOpen(p, flags, mode)
	}

	handle, size, rmode, rerrno := rpcOpen(drive, slash, flags, mode)
	if rerrno != 0 {
		if isTransport(rerrno) {
			bump(&fallbacks)
			return openResult{}, 0, false
		}
		return openResult{}, rerrno, true
	}
	if size > cfg.threshold {
		rpcClose(handle)
		return passthroughOpen(p, flags, mode)
	}
	if table.currentBytes()+size > cfg.capBytes {
		rpcClose(handle)
		return passthroughOpen(p, flags, mode)
	}

	fd, merrno := materialize(handle, size, rmode, flags)
	if merrno != 0 {
		rpcClose(handle)
		if isTransport(merrno) {
			bump(&fallbacks)
			return openResult{}, 0, false
		}
		return openResult{}, merrno, true
	}
	writable := proto.Writable(flags)
	obj := &fileObj{
		handle:    handle,
		drive:     drive,
		slashPath: slash,
		writable:  writable,
		origSize:  size,
		origMtim:  memfdMtime(fd),
		mode:      rmode,
		ino:       st.Ino,
		mtime:     st.MtimeNs,
		bytes:     size,
	}
	table.add(fd, obj)
	invalidateStat(drive, slash)
	return openResult{FD: fd}, 0, true
}

func passthroughOpen(p string, flags int32, mode uint32) (openResult, int32, bool) {
	fd, err := syscall.Open(p, int(flags), mode)
	if err != nil {
		return openResult{}, int32(errnoFromErr(err)), true
	}
	return openResult{FD: fd}, 0, true
}

func rpcOpen(drive byte, slash string, flags int32, mode uint32) (uint64, int64, uint32, int32) {
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	form.Set("flags", strconv.FormatInt(int64(flags), 10))
	form.Set("mode", strconv.FormatUint(uint64(mode&0o777), 10))
	kv, errno := rpc("open", form)
	if errno != 0 {
		return 0, 0, 0, errno
	}
	raw, err := kv.Str("handle")
	if err != nil {
		return 0, 0, 0, int32(proto.ErrnoIO)
	}
	handle, perr := strconv.ParseUint(raw, 16, 64)
	if perr != nil {
		return 0, 0, 0, int32(proto.ErrnoIO)
	}
	size, _ := kv.Int("size")
	modeRaw, _ := kv.Uint("mode")
	return handle, size, uint32(modeRaw), 0
}

func rpcClose(handle uint64) {
	form := url.Values{}
	form.Set("handle", strconv.FormatUint(handle, 16))
	_, _ = rpc("close", form)
}

// materialize 创建 memfd 并把远端内容整块拉进来（保证 mmap 读到正确数据）。
func materialize(handle uint64, size int64, mode uint32, flags int32) (int, int32) {
	fd, err := memfdCreate("dsh-wsl-shift")
	if err != nil {
		return -1, int32(errnoFromErr(err))
	}
	if err := syscall.Ftruncate(fd, size); err != nil {
		_ = syscall.Close(fd)
		return -1, int32(errnoFromErr(err))
	}
	if size > 0 {
		data, errno := rpcRead(handle, 0, size)
		if errno != 0 {
			_ = syscall.Close(fd)
			return -1, errno
		}
		if _, err := syscall.Pwrite(fd, data, 0); err != nil {
			_ = syscall.Close(fd)
			return -1, int32(errnoFromErr(err))
		}
	}
	_ = syscall.Fchmod(fd, mode&0o777)
	if proto.CloseOnExec(flags) {
		syscall.CloseOnExec(fd)
	}
	if proto.Appends(flags) {
		_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFL, uintptr(syscall.O_APPEND))
	}
	return fd, 0
}

// sysMemfdCreate 是 amd64 上的 SYS_memfd_create；Go 标准库的 syscall 没有导出它
// （golang.org/x/sys/unix 才有，而本项目坚持零第三方依赖）。
const sysMemfdCreate = 319

func memfdCreate(name string) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	r, _, e := syscall.Syscall(sysMemfdCreate, uintptr(unsafe.Pointer(p)), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func rpcRead(handle uint64, offset, length int64) ([]byte, int32) {
	form := url.Values{}
	form.Set("handle", strconv.FormatUint(handle, 16))
	form.Set("offset", strconv.FormatInt(offset, 10))
	form.Set("length", strconv.FormatInt(length, 10))
	return rpcRaw("read", form)
}

func memfdMtime(fd int) int64 {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return 0
	}
	return st.Mtim.Nano()
}

// closeFD 处理一次 close。返回 errno。
func closeFD(fd int) int32 {
	obj, ok := table.take(fd)
	if !ok {
		return int32(proto.ErrnoBadF)
	}
	var errno int32
	if obj.refs <= 0 {
		errno = flushObj(fd, obj, false)
		rpcClose(obj.handle)
	}
	if err := syscall.Close(fd); err != nil && errno == 0 {
		errno = int32(errnoFromErr(err))
	}
	if errno == 0 {
		invalidateStat(obj.drive, obj.slashPath)
	}
	return errno
}

// flushObj 在需要时把 memfd 内容整体回写（只有可写且确被改动过的文件才写）。
func flushObj(fd int, obj *fileObj, force bool) int32 {
	if !obj.writable {
		return 0
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return int32(errnoFromErr(err))
	}
	size := st.Size
	mtim := st.Mtim.Nano()
	if !force && size == obj.origSize && mtim == obj.origMtim {
		return 0
	}
	if size == 0 {
		form := url.Values{}
		form.Set("drive", string(obj.drive))
		form.Set("path", obj.slashPath)
		form.Set("size", "0")
		if _, errno := rpc("truncate", form); errno != 0 {
			return errno
		}
		obj.origSize = 0
		obj.origMtim = mtim
		return 0
	}
	data := make([]byte, size)
	n, readErr := syscall.Pread(fd, data, 0)
	if readErr != nil {
		if cfg.debug {
			logf("flush %c:%s pread failed: %v (size=%d)", obj.drive, obj.slashPath, readErr, size)
		}
		return int32(errnoFromErr(readErr))
	}
	if int64(n) != size {
		// 短读不是错误：按实际读到的长度回写，并修正记录的大小。
		if cfg.debug {
			logf("flush %c:%s short read n=%d size=%d", obj.drive, obj.slashPath, n, size)
		}
		data = data[:n]
	}
	if errno := rpcWrite(obj.handle, 0, data, true); errno != 0 {
		if cfg.debug {
			logf("flush %c:%s write back failed: errno=%d (bytes=%d)", obj.drive, obj.slashPath, errno, len(data))
		}
		return errno
	}
	obj.origSize = size
	obj.origMtim = mtim
	return 0
}

// syncFD 处理 fsync/fdatasync。
func syncFD(fd int) int32 {
	obj, ok := table.get(fd)
	if !ok {
		return int32(proto.ErrnoBadF)
	}
	return flushObj(fd, obj, true)
}

// fdStat 是 fstat 需要的元数据，附带盘符（用于取 st_dev）。
type fdStat struct {
	Stat  proto.Stat
	Drive byte
}

// fstatFD 返回 fd 对应的远端元数据；未登记时 handled=false。
func fstatFD(fd int) (fdStat, bool) {
	obj, ok := table.get(fd)
	if !ok {
		return fdStat{}, false
	}
	var st syscall.Stat_t
	size := obj.origSize
	if err := syscall.Fstat(fd, &st); err == nil {
		size = st.Size
	}
	return fdStat{
		Stat: proto.Stat{
			Mode:    obj.mode,
			Size:    size,
			MtimeNs: obj.mtime,
			AtimeNs: obj.mtime,
			CtimeNs: obj.mtime,
			Ino:     obj.ino,
			IsDir:   false,
		},
		Drive: obj.drive,
	}, true
}

// dupFD 把 oldfd 的登记复制到 newfd。
func dupFD(oldfd, newfd int) bool {
	if table.dup(oldfd, newfd) {
		return true
	}
	return false
}

func errnoFromErr(err error) syscall.Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return syscall.EIO
}
