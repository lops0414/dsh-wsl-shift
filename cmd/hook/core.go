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
	listTTLDefault   = 2 * time.Second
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

	// 预取：目录清单里顺带带回来的小文件内容上限。
	contentTTL      time.Duration
	prefetchMaxFile int64
	prefetchBudget  int64
	contentCap      int64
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

			contentTTL:      envMillis("DSH_SHIFT_CONTENT_TTL", 1000*time.Millisecond),
			prefetchMaxFile: envInt64AllowZero("DSH_SHIFT_PREFETCH_MAX_FILE", 64<<10),
			prefetchBudget:  envInt64AllowZero("DSH_SHIFT_PREFETCH_BUDGET", 8<<20),
			contentCap:      envInt64("DSH_SHIFT_CONTENT_CAP", 64<<20),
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

// envInt64AllowZero 允许 0（0 表示关闭该特性）。
func envInt64AllowZero(name string, def int64) int64 {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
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
	logOnce     sync.Once
	statMu      sync.Mutex
	hits        int64
	misses      int64
	fallbacks   int64
	rpcCalls    int64
	rpcOK       int64 // 成功返回（errno==0）的 RPC 次数：只有它增长才证明加速真的生效
	rpcNs       int64 // 累计 RPC 往返耗时（含等待）
	contentHit  int64
	contentMiss int64
	inoAdds     int64
	inoEvents   int64
	opCalls     int64 // 进入过 Go 的调用总数
	opNs        int64 // 这些调用在 Go 里花的时间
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

// addRPC 记录一次 RPC 的耗时。
func addRPC(d time.Duration) {
	statMu.Lock()
	rpcCalls++
	rpcNs += int64(d)
	statMu.Unlock()
}

// rpcByOp 按操作名累计 RPC 次数与耗时，便于定位「谁在发 RPC」。
var rpcByOp = map[string]*[2]int64{}

func addRPCop(op string, d time.Duration) {
	statMu.Lock()
	v := rpcByOp[op]
	if v == nil {
		v = &[2]int64{}
		rpcByOp[op] = v
	}
	v[0]++
	v[1] += int64(d)
	statMu.Unlock()
}

// TopRPC 返回按耗时降序的 RPC 明细（op, 次数, 毫秒）。
func TopRPC(limit int) []struct {
	Op    string
	Calls int64
	Ms    int64
} {
	statMu.Lock()
	type row struct {
		op    string
		calls int64
		ms    int64
	}
	rows := make([]row, 0, len(rpcByOp))
	for k, v := range rpcByOp {
		rows = append(rows, row{k, v[0], v[1] / 1_000_000})
	}
	statMu.Unlock()
	for i := 0; i < len(rows); i++ {
		for j := i + 1; j < len(rows); j++ {
			if rows[j].ms > rows[i].ms {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]struct {
		Op    string
		Calls int64
		Ms    int64
	}, 0, len(rows))
	for _, r := range rows {
		out = append(out, struct {
			Op    string
			Calls int64
			Ms    int64
		}{r.op, r.calls, r.ms})
	}
	return out
}

// addOp 记录一次进入 Go 的调用及其耗时（用于区分「RPC 慢」还是「cgo/锁慢」）。
func addOp(start time.Time) {
	d := int64(time.Since(start))
	statMu.Lock()
	opCalls++
	opNs += d
	statMu.Unlock()
}

// ContentStats 返回内容缓存命中/未命中。
func ContentStats() (hit, miss int64) {
	statMu.Lock()
	defer statMu.Unlock()
	return contentHit, contentMiss
}

// InotifyStats 返回 inotify 桥接计数。
func InotifyStats() (adds, events int64) {
	statMu.Lock()
	defer statMu.Unlock()
	return inoAdds, inoEvents
}

// Stats 返回计数快照，供 atexit 输出。
func Stats() (hitsN, missesN, fallbacksN, rpcN, rpcOKN int64) {
	statMu.Lock()
	defer statMu.Unlock()
	return hits, misses, fallbacks, rpcCalls, rpcOK
}

// Timings 返回累计耗时快照（纳秒）。
func Timings() (rpcCallsN, rpcNanoseconds, opCallsN, opNanoseconds int64) {
	statMu.Lock()
	defer statMu.Unlock()
	return rpcCalls, rpcNs, opCalls, opNs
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
	started := time.Now()
	ok := false
	defer func() {
		d := time.Since(started)
		addRPC(d)
		addRPCop(op, d)
		if ok {
			bump(&rpcOK)
		}
	}()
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
	ok = true
	return kv, 0
}

// rpcRaw 用于需要二进制/条目流响应的 read、readdir。
//
// Accept 仍然声明 KV：/rpc/read 直接回二进制（服务端不看 Accept），
// /rpc/readdir 则需要 KV 条目流而不是 JSON。
// rpcRawAge 与 rpcRaw 相同，但额外返回服务端标注的「这份清单缓存了多久（毫秒）」。
// 只用于 readdir：清单太旧时不能拿它推断“文件不存在”。
func rpcRawAge(op string, form url.Values) ([]byte, int64, int32) {
	started := time.Now()
	ok := false
	defer func() {
		d := time.Since(started)
		addRPC(d)
		addRPCop(op, d)
		if ok {
			bump(&rpcOK)
		}
	}()
	req, err := http.NewRequest(http.MethodPost, cfg.endpoint+"/rpc/"+op, nil)
	if err != nil {
		return nil, 0, proto.ErrnoInval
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
		return nil, 0, proto.ErrnoTransport
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, proto.ErrnoTransport
	}
	if resp.StatusCode != http.StatusOK {
		if kv, perr := proto.ParseKV(body); perr == nil {
			if e := kv.ErrnoOf(); e != nil {
				var pe *proto.Error
				if errors.As(e, &pe) {
					return nil, 0, pe.Errno
				}
			}
		}
		return nil, 0, proto.ErrnoIO
	}
	var ageMs int64
	if raw := resp.Header.Get("X-DSH-Age-Ms"); raw != "" {
		if v, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			ageMs = v
		}
	}
	ok = true
	return body, ageMs, 0
}

func rpcRaw(op string, form url.Values) ([]byte, int32) {
	started := time.Now()
	ok := false
	defer func() {
		d := time.Since(started)
		addRPC(d)
		addRPCop(op, d)
		if ok {
			bump(&rpcOK)
		}
	}()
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
	ok = true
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
	started := time.Now()
	defer func() { addRPC(time.Since(started)) }()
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
	// listing 保存最近一次拉取的目录条目名集合，用于“负查找”：
	// 父目录清单里没有这个名字时直接返回 ENOENT，不必为每个不存在的
	// .gitignore/.git/.jj 检查各发一次 RPC（实测占 rg 的 250+ 次 RPC）。
	listing = make(map[string]map[string]struct{}, 256)
	// listingAge 是清单在服务端缓存了多久（毫秒）。清单越旧，越不能拿它否定存在性。
	listingAge = make(map[string]int64, 256)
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
	entries, ageMs, errno := readdirRemoteAge(drive, parent)
	if errno != 0 {
		return
	}
	names := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		putStatFromListing(cacheKey(drive, joinRemote(parent, e.Name)), e.Stat())
		names[e.Name] = struct{}{}
	}
	primedMu.Lock()
	primed[key] = nowNano()
	listing[key] = names
	// 服务端把这条清单缓存了 ageMs 毫秒：只有足够新的清单才能用来推断“不存在”。
	listingAge[key] = ageMs
	primedMu.Unlock()
}

// knownMissing 判断某个路径能否由“父目录清单”直接判定为不存在。
// 只在清单足够新（listTTL 内）时下结论，避免把别处刚创建的文件误判成 ENOENT。
func knownMissing(drive byte, slash string) bool {
	parent := parentSlash(slash)
	if parent == slash {
		return false
	}
	name := slash[len(parent):]
	if len(name) > 0 && name[0] == '/' {
		name = name[1:]
	}
	if name == "" {
		return false
	}
	key := cacheKey(drive, parent)
	primedMu.Lock()
	names, ok := listing[key]
	fetchedAt := primed[key]
	staleMs := listingAge[key]
	primedMu.Unlock()
	if !ok || cfg.listTTL <= 0 || nowNano()-fetchedAt > int64(cfg.listTTL) {
		return false
	}
	// 清单在服务端就可能已经旧了（别的进程刚创建的文件我们看不到）。
	// 超过 100ms 的清单一律不用于“不存在”判定，改为发一次单条 stat 确认。
	if staleMs > 100 {
		return false
	}
	_, present := names[name]
	return !present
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
	dropContent(drive, slash)
	dropContent(drive, parentSlash(slash))
	dropNegative(cacheKey(drive, slash))
	primedMu.Lock()
	delete(listing, cacheKey(drive, parentSlash(slash)))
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
	if negativeHit(key) {
		if cfg.debug {
			logf("stat neg-hit %c:%s", drive, slash)
		}
		return proto.Stat{}, int32(proto.ErrnoNoEnt)
	}
	// 注意：这里**不**用父目录清单推断“文件不存在”。
	// 清单可能比磁盘旧（别的进程、或用 O_TMPFILE/linkat 等我们拦不到的路径刚创建了文件），
	// 据此返回 ENOENT 会让 gcc/ld 刚生成的输出文件“看不见”——这是数据正确性事故。
	// 宁可多发一次 stat RPC：只有服务端明确回 ENOENT 才算不存在。

	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	if cfg.debug {
		logf("stat-rpc %c:%s", drive, slash)
	}
	kv, errno := rpc("stat", form)
	if errno != 0 {
		if cfg.debug {
			logf("stat %c:%s failed errno=%d", drive, slash, errno)
		}
		// 只有服务端**明确**回 ENOENT 才进负缓存：这是权威结论（不是从旧清单推断的），
		// 能让 .gitignore/.git 这类反复探测的不存在路径省掉重复 RPC。
		if errno == int32(proto.ErrnoNoEnt) {
			putNegative(key)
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

// 负缓存：记录“这个路径确实不存在”的短 TTL 结论。
var (
	negMu sync.Mutex
	neg   = make(map[string]int64, 1024)
)

func putNegative(key string) {
	if cfg.ttl <= 0 {
		return
	}
	negMu.Lock()
	if len(neg) > 1<<16 {
		neg = make(map[string]int64, 1024)
	}
	neg[key] = nowNano() + int64(cfg.ttl)
	negMu.Unlock()
}

func negativeHit(key string) bool {
	negMu.Lock()
	exp, ok := neg[key]
	if ok && exp <= nowNano() {
		delete(neg, key)
		ok = false
	}
	negMu.Unlock()
	return ok
}

func dropNegative(key string) {
	negMu.Lock()
	delete(neg, key)
	negMu.Unlock()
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

	// 符号链接一律直通 9P：Windows 侧打不开 WSL 创建的 LX_SYMLINK reparse point，
	// 走 RPC 会得到 EIO；9P 本身能正确解析。链接很少，慢一点无所谓。
	if exists && proto.IsLinkMode(st.Mode) {
		return passthroughOpen(p, flags, mode)
	}

	// 大文件直接交给真实 9P fd：保证 mmap/顺序读语义完全正确。
	if exists && !proto.Creates(flags) && !proto.Truncates(flags) && st.Size > cfg.threshold {
		return passthroughOpen(p, flags, mode)
	}

	// 该目录里第一次真正读文件：异步预取整个目录的小文件内容。
	// 这样只做元数据的工具（git status / ls / find）完全不付内容读取成本，
	// 而逐文件读取的工具（rg / grep）在后续 99 次打开时全部本地命中。
	if exists && !proto.Writable(flags) && !proto.Truncates(flags) {
		prefetchDirSync(drive, parentSlash(slash))
	}

	// 只读打开 + 目录清单已带回内容：整块本地物化，零 RPC。
	// 这是 rg/grep 这类逐文件读取工具的主要加速来源。
	if exists && !proto.Writable(flags) && !proto.Truncates(flags) {
		data, ok := cachedContent(drive, slash)
		if cfg.debug {
			logf("open content %c:%s hit=%v len=%d size=%d", drive, slash, ok, len(data), st.Size)
		}
		if ok && (!proto.Creates(flags) || int64(len(data)) == st.Size) {
			fd, merr := materializeBytes(data, st.Mode, flags)
			if merr == 0 {
				table.add(fd, &fileObj{
					handle:    0, // 0 表示纯本地，close 时不需要 RPC
					drive:     drive,
					slashPath: slash,
					writable:  false,
					origSize:  int64(len(data)),
					origMtim:  memfdMtime(fd),
					mode:      st.Mode,
					ino:       st.Ino,
					mtime:     st.MtimeNs,
					bytes:     int64(len(data)),
				})
				return openResult{FD: fd}, 0, true
			}
		}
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
	// 只在“这次打开可能改变了文件”时失效缓存。
	// 早期版本无条件失效，连只读打开都会把内容缓存删掉，
	// 于是同一文件第二次 open 又要走 open+read+close 三条 RPC（实测 1.6ms/次）。
	if writable || proto.Truncates(flags) || !exists {
		invalidateStat(drive, slash)
	}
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

// materializeBytes 用已知内容创建一个 memfd（不走 RPC）。
func materializeBytes(data []byte, mode uint32, flags int32) (int, int32) {
	fd, err := memfdCreate("dsh-wsl-shift")
	if err != nil {
		return -1, int32(errnoFromErr(err))
	}
	size := int64(len(data))
	if err := syscall.Ftruncate(fd, size); err != nil {
		_ = syscall.Close(fd)
		return -1, int32(errnoFromErr(err))
	}
	if size > 0 {
		if _, err := syscall.Pwrite(fd, data, 0); err != nil {
			_ = syscall.Close(fd)
			return -1, int32(errnoFromErr(err))
		}
	}
	_ = syscall.Fchmod(fd, mode&0o777)
	if proto.CloseOnExec(flags) {
		syscall.CloseOnExec(fd)
	}
	return fd, 0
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
		if obj.handle != 0 {
			rpcClose(obj.handle)
		}
	}
	if err := syscall.Close(fd); err != nil && errno == 0 {
		errno = int32(errnoFromErr(err))
	}
	// 只有写过的文件才需要失效缓存；只读关闭去失效会把内容缓存和目录清单
	// 一起删掉，导致下一次 open 又走 readdir+open+read+close 四条 RPC。
	if errno == 0 && obj.writable {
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
		// 句柄可能已被服务端空闲回收（客户端崩溃/长事务时会发生）。
		// 这种情况下按路径重开一次再写，保证数据一定落到磁盘上，而不是丢掉。
		if errno == int32(proto.ErrnoBadF) || errno == int32(proto.ErrnoNoEnt) {
			if handle, _, _, oerrno := rpcOpen(obj.drive, obj.slashPath, proto.O_WRONLY|proto.O_CREAT|proto.O_TRUNC, obj.mode); oerrno == 0 {
				werr := rpcWrite(handle, 0, data, false)
				rpcClose(handle)
				if werr == 0 {
					obj.handle = 0
					obj.origSize = size
					obj.origMtim = mtim
					return 0
				}
				return werr
			}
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
