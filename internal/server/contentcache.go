//go:build windows

package server

// contentcache.go —— 服务端的小文件内容缓存。
//
// 目的：rg / grep 这类工具会反复读同一批源文件（每次运行一个新进程）。
// WSL 侧的内容缓存随进程消失，所以把「读过的字节」在服务端留一小会儿：
// 第二次运行同一个 grep 时，整条链路上没有任何 NTFS 读，只剩 RPC。
//
// 正确性：条目用 (size, mtime) 校验，一旦文件变化立即失效；另有 TTL 兜底。
// 内存：总量上限（默认 128MB），超过整体清空，不做复杂 LRU。

import (
	"strings"
	"sync"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

type contentEntry struct {
	data    []byte
	size    int64
	mtimeNs int64
	expires int64
}

type contentCache struct {
	ttl   time.Duration
	cap   int64
	mu    sync.Mutex
	items map[string]contentEntry
	bytes int64
}

func newContentCache(ttl time.Duration, capBytes int64) *contentCache {
	return &contentCache{
		ttl:   ttl,
		cap:   capBytes,
		items: make(map[string]contentEntry, 1024),
	}
}

func contentKey(drive byte, slashPath string) string {
	return strings.ToUpper(string(drive)) + ":" + strings.ToLower(slashPath)
}

// Get 返回仍然有效的内容；size/mtime 不匹配视为失效。
func (c *contentCache) Get(drive byte, slashPath string, size, mtimeNs int64) ([]byte, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	now := time.Now().UnixNano()
	c.mu.Lock()
	item, ok := c.items[contentKey(drive, slashPath)]
	c.mu.Unlock()
	if !ok || item.expires <= now || item.size != size || item.mtimeNs != mtimeNs {
		return nil, false
	}
	return item.data, true
}

// Put 写入内容（同一路径覆盖时修正计数）。
func (c *contentCache) Put(drive byte, slashPath string, data []byte, size, mtimeNs int64) {
	if c == nil || c.ttl <= 0 || len(data) == 0 {
		return
	}
	key := contentKey(drive, slashPath)
	c.mu.Lock()
	if old, ok := c.items[key]; ok {
		c.bytes -= int64(len(old.data))
		delete(c.items, key)
	}
	if c.bytes+int64(len(data)) > c.cap {
		c.items = make(map[string]contentEntry, 1024)
		c.bytes = 0
	}
	c.items[key] = contentEntry{data: data, size: size, mtimeNs: mtimeNs, expires: time.Now().Add(c.ttl).UnixNano()}
	c.bytes += int64(len(data))
	c.mu.Unlock()
}

// drop 让某个路径的内容立刻失效（收到远端变更事件时调用）。
func (c *contentCache) drop(drive byte, slashPath string) {
	if c == nil {
		return
	}
	key := contentKey(drive, slashPath)
	c.mu.Lock()
	if old, ok := c.items[key]; ok {
		c.bytes -= int64(len(old.data))
		delete(c.items, key)
	}
	c.mu.Unlock()
}

// 编译期确认 proto 仍被引用（元数据在调用处使用）。
var _ = proto.ModeReg
