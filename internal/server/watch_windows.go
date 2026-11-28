//go:build windows

package server

// watch_windows.go 实现阶段三的文件变更通知：
// ReadDirectoryChangesW（每个订阅根一个 goroutine）→ 扇出到 SSE 订阅者。
//
// 契约：
//   - 根路径来自 `GET /rpc/watch?drive=D&path=/contribute/proj`，校验盘符与路径后
//     打开目录句柄（FILE_FLAG_BACKUP_SEMANTICS，子树监控）。
//   - 事件按 Windows 原样上报（add/remove/modify/rename_old/rename_new），不做聚合：
//     去重由客户端做，代价更低也更可控（客户端能按自己的缓存粒度判断）。
//   - 每个根只开一条 ReadDirectoryChangesW 循环，多个 SSE 订阅者共享（扇出）。
//   - 同时顺手失效服务端自己的元数据/内容缓存，保证事件到达后下一次 RPC 就是新值。
//   - 句柄关闭即退出循环；订阅者全部断开后关闭句柄，不泄漏。

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/xiaoy/dsh-wsl-shift/internal/cache"
	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"github.com/xiaoy/dsh-wsl-shift/internal/winfs"
)

// Windows 通知动作（FILE_NOTIFY_INFORMATION.Action）
const (
	actionAdded       = 1
	actionRemoved     = 2
	actionModified    = 3
	actionRenamedOld  = 4
	actionRenamedNew  = 5
	notifyFilterAll   = 0x1 | 0x2 | 0x4 | 0x8 | 0x10 | 0x40 | 0x100 // 名字/属性/大小/时间/创建/安全
	notifyBufferBytes = 64 << 10
)

var procReadDirectoryChangesW = syscall.NewLazyDLL("kernel32.dll").NewProc("ReadDirectoryChangesW")

// watchEvent 是一条远端变更。
type watchEvent struct {
	Op        string // add | remove | modify | rename_old | rename_new
	Drive     byte
	SlashPath string // 以 "/" 开头、相对盘符
}

// watchRoot 是一个被监控的目录（子树）。
type watchRoot struct {
	key    string
	dirWin string
	drive  byte
	slash  string

	mu     sync.Mutex
	handle syscall.Handle
	subs   map[chan watchEvent]struct{}
	closed bool
	wg     sync.WaitGroup
}

type watchHub struct {
	srv *Server

	mu    sync.Mutex
	roots map[string]*watchRoot
}

func newWatchHub(s *Server) *watchHub {
	return &watchHub{srv: s, roots: make(map[string]*watchRoot, 8)}
}

// subscribe 注册一个订阅者；返回事件通道与取消函数。
func (h *watchHub) subscribe(drive byte, slash string) (<-chan watchEvent, func(), error) {
	key := string(drive) + ":" + strings.ToLower(slash)

	h.mu.Lock()
	root, ok := h.roots[key]
	if !ok {
		win, err := winfs.WindowsPath(drive, slash)
		if err != nil {
			h.mu.Unlock()
			return nil, nil, err
		}
		fi, err := os.Stat(win)
		if err != nil || !fi.IsDir() {
			h.mu.Unlock()
			return nil, nil, errors.New("watch: 目标不是可监控的目录")
		}
		root = &watchRoot{key: key, dirWin: win, drive: drive, slash: slash, subs: make(map[chan watchEvent]struct{})}
		h.roots[key] = root
		root.wg.Add(1)
		go root.run(h)
	}
	ch := make(chan watchEvent, 256)
	root.mu.Lock()
	root.subs[ch] = struct{}{}
	root.mu.Unlock()
	h.mu.Unlock()

	cancel := func() {
		root.mu.Lock()
		if _, ok := root.subs[ch]; ok {
			delete(root.subs, ch)
			if len(root.subs) == 0 {
				root.closeHandle() // 唤醒阻塞中的 ReadDirectoryChangesW
			}
		}
		root.mu.Unlock()
		h.gc(root)
	}
	return ch, cancel, nil
}

func (h *watchHub) gc(root *watchRoot) {
	root.mu.Lock()
	empty := len(root.subs) == 0 && root.handle == 0
	root.mu.Unlock()
	if !empty {
		return
	}
	h.mu.Lock()
	if cur, ok := h.roots[root.key]; ok && cur == root {
		delete(h.roots, root.key)
	}
	h.mu.Unlock()
}

func (h *watchHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.roots)
}

func (r *watchRoot) closeHandle() {
	if r.handle != 0 {
		syscall.CloseHandle(r.handle)
		r.handle = 0
	}
}

func (r *watchRoot) run(h *watchHub) {
	defer r.wg.Done()

	ptr, err := syscall.UTF16PtrFromString(r.dirWin)
	if err != nil {
		return
	}
	handle, err := syscall.CreateFile(ptr,
		syscall.FILE_LIST_DIRECTORY,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = syscall.CloseHandle(handle)
		return
	}
	r.handle = handle
	r.mu.Unlock()

	buf := make([]byte, notifyBufferBytes)
	for {
		var returned uint32
		rc, _, _ := procReadDirectoryChangesW.Call(
			uintptr(handle),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(1), // 监控子树
			uintptr(notifyFilterAll),
			uintptr(unsafe.Pointer(&returned)),
			0, 0)
		if rc == 0 {
			return // 句柄被关闭（订阅者走光）或出错
		}
		if returned == 0 {
			continue
		}
		r.dispatch(buf[:returned], h)
	}
}

// dispatch 解析 FILE_NOTIFY_INFORMATION 链并扇出。
func (r *watchRoot) dispatch(buf []byte, h *watchHub) {
	off := 0
	for off+12 <= len(buf) {
		next := binary.LittleEndian.Uint32(buf[off:])
		action := binary.LittleEndian.Uint32(buf[off+4:])
		nameLen := binary.LittleEndian.Uint32(buf[off+8:])
		if nameLen > uint32(len(buf)-off-12) || nameLen%2 != 0 {
			return
		}
		raw := buf[off+12 : off+12+int(nameLen)]
		name := decodeUTF16(raw)

		op := ""
		switch action {
		case actionAdded:
			op = "add"
		case actionRemoved:
			op = "remove"
		case actionModified:
			op = "modify"
		case actionRenamedOld:
			op = "rename_old"
		case actionRenamedNew:
			op = "rename_new"
		}
		if op != "" && name != "" {
			slashPath := r.slash
			if !strings.HasSuffix(slashPath, "/") {
				slashPath += "/"
			}
			slashPath += strings.ReplaceAll(name, `\`, "/")
			ev := watchEvent{Op: op, Drive: r.drive, SlashPath: slashPath}

			// 服务端自己的缓存立刻失效：事件到了，下一次 RPC 就该是新值。
			h.srv.invalidateForEvent(r.drive, slashPath)

			r.mu.Lock()
			for ch := range r.subs {
				select {
				case ch <- ev:
				default: // 订阅者太慢：丢事件好过阻塞整个监控
				}
			}
			r.mu.Unlock()
		}

		if next == 0 {
			return
		}
		off += int(next)
	}
}

func decodeUTF16(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:]))
	}
	return string(utf16.Decode(u))
}

// invalidateForEvent 让服务端缓存与事件同步。
func (s *Server) invalidateForEvent(drive byte, slashPath string) {
	s.meta.Invalidate(cache.Key(drive, slashPath))
	parent := slashPath
	if i := strings.LastIndex(parent, "/"); i > 0 {
		parent = parent[:i]
	}
	s.meta.Invalidate(cache.Key(drive, parent))
	s.content.drop(drive, slashPath)
}

// handleWatch 是 GET /rpc/watch 的实现（SSE）。
func (s *Server) handleWatch(w http.ResponseWriter, r *http.Request) {
	args := map[string]string{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			args[k] = v[0]
		}
	}
	drive, slashPath, _, perr := s.resolve(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}

	ch, cancel, err := s.watch.subscribe(drive, slashPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "watch"))
		return
	}
	defer cancel()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, r, &proto.Error{Errno: proto.ErrnoInval, Msg: "watch: streaming unsupported"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriter(w)
	fmt.Fprintf(bw, ": connected\n\n")
	bw.Flush()
	flusher.Flush()

	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			fmt.Fprintf(bw, ": ping\n\n")
			if bw.Flush() != nil {
				return
			}
			flusher.Flush()
		case ev := <-ch:
			fmt.Fprintf(bw, "event: change\ndata: op=%s drive=%s path=%s\n\n", ev.Op, string(ev.Drive), ev.SlashPath)
			if bw.Flush() != nil {
				return
			}
			flusher.Flush()
		}
	}
}
