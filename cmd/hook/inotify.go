//go:build linux

package main

// inotify.go 实现阶段三的原生 inotify 桥接。
//
// 思路（不用 FUSE、不注入内核事件）：
//   1. 程序调用 inotify_add_watch(fd, "/mnt/d/proj") 时，我们在**影子目录**上挂一个
//      真实的 inotify watch——影子目录本来就已经把远端条目物化成同名文件/目录；
//   2. 同时向 Server 订阅 `/rpc/watch`（ReadDirectoryChangesW，带子树）；
//   3. 远端发生变更时，SSE 把事件送回来，我们**修改影子目录里对应的条目**
//      （建文件/删文件/写字节），于是内核自然地把 IN_CREATE/IN_DELETE/IN_MODIFY
//      投递给程序——事件名与真实文件名一致，因为影子目录和远端目录是同一批名字；
//   4. 顺带失效本进程的 stat/内容缓存，让后续 stat/read 立刻看到新值。
//
// 这样程序拿到的是**真正的 inotify 事件**（可以 epoll/select，可以 IN_ISDIR），
// 只是时延由 SSE（毫秒级）而不是内核决定。命名/语义完全兼容，不需要程序配合。

import (
	"bufio"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"time"
	"unsafe"
)

const sysInotifyAddWatch = 254
const sysInotifyRmWatch = 255

type inoKey struct {
	fd int
	wd int
}

type inoWatch struct {
	fd      int
	wd      int
	drive   byte
	slash   string // 真实路径（/d/proj/...）
	shadow  string // 影子路径
	isDir   bool
	mask    uint32
	rootKey string // 远端订阅根（目录路径）
}

var (
	inoMu      sync.Mutex
	inoWatches = make(map[inoKey]*inoWatch, 64)
	inoRoots   = make(map[string]*sseWatcher, 8)

	// 去抖：同一条 (op,path) 在 100ms 内只往内核投递一次。
	// Windows 侧一次写会连发 modify/rename 多条事件，不去抖会让程序收到事件风暴。
	inoDebounce = make(map[string]int64, 256)

	// rename 配对：ReadDirectoryChangesW 只有 rename_old/rename_new，没有 cookie。
	// 先记下旧路径，若 300ms 内来了新路径就做一次真实 rename（内核据此发出
	// IN_MOVED_FROM/IN_MOVED_TO）；否则按删除处理。
	inoPendingRename = make(map[string]*renamePending, 64)
)

type renamePending struct {
	drive    byte
	slash    string
	shadow   string
	deadline int64
}

// shadowPathOf 返回影子目录里对应的路径（不保证存在）。
func shadowPathOf(abs string) (drive byte, slash, shadow string, ok bool) {
	drive, slash, ok = parseMountPath(abs)
	if !ok {
		return 0, "", "", false
	}
	return drive, slash, shadowPath(drive, slash), true
}

// inotifyAddWatch 处理一次 inotify_add_watch；返回 wd，<0 表示应回落到真实调用。
func inotifyAddWatch(fd int, abs string, mask uint32) int {
	drive, slash, shadow, ok := shadowPathOf(abs)
	if !ok {
		return -1
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 && errno != int32(0) {
		return -1 // 不存在：交给真实调用去报错
	}
	isDir := proto.IsDirMode(st.Mode)

	// 影子路径必须先在本地存在，否则 inotify_add_watch 无对象可挂。
	if isDir {
		if _, err := ensureShadowDir(drive, slash); err != nil {
			return -1
		}
	} else {
		if err := ensurePlaceholder(shadow); err != nil {
			return -1
		}
	}

	p, err := syscall.BytePtrFromString(shadow)
	if err != nil {
		return -1
	}
	wd, _, errnoRaw := syscall.Syscall(sysInotifyAddWatch, uintptr(fd), uintptr(unsafe.Pointer(p)), uintptr(mask))
	if errnoRaw != 0 {
		return -1
	}

	root := parentSlash(slash)
	if isDir {
		root = slash
	}
	key := string(drive) + ":" + root

	inoMu.Lock()
	inoWatches[inoKey{fd: fd, wd: int(wd)}] = &inoWatch{
		fd: fd, wd: int(wd), drive: drive, slash: slash,
		shadow: shadow, isDir: isDir, mask: mask, rootKey: key,
	}
	inoMu.Unlock()

	ensureSSEWatcher(drive, root)
	bump(&inoAdds)
	return int(wd)
}

// inotifyRmWatch 处理 inotify_rm_watch。
func inotifyRmWatch(fd, wd int) int {
	inoMu.Lock()
	delete(inoWatches, inoKey{fd: fd, wd: wd})
	inoMu.Unlock()
	rc, _, _ := syscall.Syscall(sysInotifyRmWatch, uintptr(fd), uintptr(uint32(wd)), 0)
	return int(rc)
}

// ---- SSE 订阅 ----

type sseWatcher struct {
	drive byte
	slash string
	key   string

	mu   sync.Mutex
	subs map[string]struct{} // 需要通知的真实路径（目录或文件）
}

func ensureSSEWatcher(drive byte, root string) *sseWatcher {
	key := string(drive) + ":" + root
	inoMu.Lock()
	w, ok := inoRoots[key]
	if !ok {
		w = &sseWatcher{drive: drive, slash: root, key: key, subs: make(map[string]struct{})}
		inoRoots[key] = w
		go w.run()
	}
	inoMu.Unlock()
	w.addSub(root) // 订阅根自己也要被覆盖（目录表示整个子树）
	return w
}

// addSub 登记需要关注的真实路径（目录表示其子树，文件表示它自己）。
func (w *sseWatcher) addSub(slash string) {
	w.mu.Lock()
	w.subs[slash] = struct{}{}
	w.mu.Unlock()
}

func (w *sseWatcher) covers(target string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for sub := range w.subs {
		if sub == target {
			return true
		}
		if strings.HasPrefix(target, sub+"/") {
			return true
		}
	}
	return false
}

// sseEvent 是服务端推送的一条变更。
type sseEvent struct {
	Op    string
	Drive string
	Path  string
}

func (w *sseWatcher) run() {
	backoff := 200 * time.Millisecond
	for {
		err := w.stream()
		if err == nil {
			backoff = 200 * time.Millisecond
		}
		// 断线重连：Server 重启（端口/token 变化）后本连接会失效，
		// 这里带退避重试，最长 5s，避免把进程卡死也避免风暴。
		time.Sleep(backoff)
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func (w *sseWatcher) stream() error {
	// 流式请求：不能用带 Timeout 的 client（会掐断长连接）。
	client := &http.Client{Transport: &http.Transport{
		MaxIdleConns:          2,
		IdleConnTimeout:       0,
		DisableCompression:    true,
		ResponseHeaderTimeout: 10 * time.Second,
	}}
	url := cfg.endpoint + "/rpc/watch?drive=" + string(w.drive) + "&path=" + escapeQuery(w.slash)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-DSH-Token", cfg.token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errStatus(resp.StatusCode)
	}

	if cfg.debug {
		logf("watch connected %c:%s", w.drive, w.slash)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 4096), 1<<20)
	var data string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		case line == "":
			if data != "" {
				ev := parseSSEEvent(data)
				if cfg.debug {
					logf("watch event op=%s path=%c:%s", ev.Op, w.drive, ev.Path)
				}
				w.dispatch(ev)
				data = ""
			}
		}
	}
	return sc.Err()
}

func parseSSEEvent(data string) sseEvent {
	var ev sseEvent
	for _, field := range strings.Split(data, " ") {
		if i := strings.IndexByte(field, '='); i > 0 {
			k, v := field[:i], field[i+1:]
			switch k {
			case "op":
				ev.Op = v
			case "drive":
				ev.Drive = v
			case "path":
				ev.Path = v
			}
		}
	}
	return ev
}

// dispatch 把远端事件翻译成本地 inotify 事件（通过改写影子条目触发）。
func (w *sseWatcher) dispatch(ev sseEvent) {
	if ev.Op == "" || ev.Path == "" || !w.covers(ev.Path) {
		if cfg.debug {
			logf("watch skip op=%q path=%q covered=%v", ev.Op, ev.Path, w.covers(ev.Path))
		}
		return
	}
	drive := w.drive
	slash := ev.Path

	// 缓存先失效：事件到了，下一次 stat/read 必须看到新值。
	invalidateStat(drive, slash)
	dropContent(drive, slash)
	dropNegative(cacheKey(drive, slash))
	invalidateDirTTL(drive, parentSlash(slash))

	shadow := shadowPath(drive, slash)
	switch ev.Op {
	case "add":
		if !debounced(ev.Op, slash) {
			touchShadowCreate(shadow, drive, slash)
		}
	case "modify":
		if !debounced(ev.Op, slash) {
			touchShadowModify(shadow, drive, slash)
		}
	case "remove":
		pairRenameDrop(drive, slash)
		removeShadow(shadow, drive, slash)
	case "rename_old":
		pairRenameOld(drive, slash, shadow)
	case "rename_new":
		if !pairRenameNew(drive, slash, shadow) && !debounced(ev.Op, slash) {
			touchShadowCreate(shadow, drive, slash)
		}
	}
	bump(&inoEvents)
}

// debounced 返回 true 表示这次事件应被丢弃。
func debounced(op, slash string) bool {
	key := op + "|" + slash
	now := nowNano()
	inoMu.Lock()
	last, ok := inoDebounce[key]
	if ok && now-last < int64(100*time.Millisecond) {
		inoMu.Unlock()
		return true
	}
	if len(inoDebounce) > 4096 {
		inoDebounce = make(map[string]int64, 256)
	}
	inoDebounce[key] = now
	inoMu.Unlock()
	return false
}

func pairRenameOld(drive byte, slash, shadow string) {
	key := string(drive) + ":" + parentSlash(slash)
	p := &renamePending{drive: drive, slash: slash, shadow: shadow, deadline: nowNano() + int64(300*time.Millisecond)}
	inoMu.Lock()
	inoPendingRename[key] = p
	inoMu.Unlock()

	// 超时仍没等到 rename_new：说明是移出监控树，按删除处理。
	time.AfterFunc(400*time.Millisecond, func() {
		inoMu.Lock()
		still, ok := inoPendingRename[key]
		if ok && still == p {
			delete(inoPendingRename, key)
		}
		inoMu.Unlock()
		if ok && still == p {
			removeShadow(shadow, drive, slash)
		}
	})
}

func pairRenameNew(drive byte, slash, shadow string) bool {
	key := string(drive) + ":" + parentSlash(slash)
	inoMu.Lock()
	p, ok := inoPendingRename[key]
	if ok {
		delete(inoPendingRename, key)
	}
	inoMu.Unlock()
	if !ok || p == nil {
		return false
	}
	_ = os.MkdirAll(filepath.Dir(shadow), 0o755)
	if err := os.Rename(p.shadow, shadow); err != nil {
		// 物理 rename 不成（类型不同/旧条目已不在）：退化成 create。
		touchShadowCreate(shadow, drive, slash)
	}
	return true
}

func pairRenameDrop(drive byte, slash string) {
	key := string(drive) + ":" + parentSlash(slash)
	inoMu.Lock()
	if p, ok := inoPendingRename[key]; ok && p.slash == slash {
		delete(inoPendingRename, key)
	}
	inoMu.Unlock()
}

func touchShadowCreate(shadow string, drive byte, slash string) {
	if _, err := os.Lstat(shadow); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(shadow), 0o755); err != nil {
		return
	}
	st, errno := statRemote(drive, slash)
	if errno != 0 {
		return
	}
	if proto.IsDirMode(st.Mode) {
		_ = os.MkdirAll(shadow, 0o755)
		return
	}
	f, err := os.OpenFile(shadow, os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_ = f.Close()
	}
}

func removeShadow(shadow string, drive byte, slash string) {
	invalidateDirTTL(drive, parentSlash(slash))
	_ = os.RemoveAll(shadow)
}

func touchShadowModify(shadow string, drive byte, slash string) {
	// 让内核看到一次真实的写：写一个字节再截断回原样。
	if _, err := os.Lstat(shadow); err != nil {
		touchShadowCreate(shadow, drive, slash)
		return
	}
	_ = os.Chmod(shadow, 0o644)
	f, err := os.OpenFile(shadow, os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write([]byte{'x'})
	_ = f.Close()
	_ = os.Truncate(shadow, 0)
}

// ---- 小工具 ----

func escapeQuery(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '/', c == '-', c == '_', c == '.':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte("0123456789ABCDEF"[c>>4])
			b.WriteByte("0123456789ABCDEF"[c&0xf])
		}
	}
	return b.String()
}

type errStatus int

func (e errStatus) Error() string { return "sse: status " + itoa64(int64(e)) }
