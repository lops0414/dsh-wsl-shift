// Package cache 提供 Server 侧的元数据 TTL 缓存：stat 与目录清单。
//
// 设计要点：
//   - key 由调用方构造成 "盘符:小写路径"，保证 Windows 大小写不敏感语义；
//   - 写操作由 handler 主动失效受影响路径与父目录，不依赖后台扫描；
//   - 容量上限触发时清理过期项，仍然超限则整体清空（缓存永远只是优化）。
package cache

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// DefaultMaxEntries 是缓存条目上限，防止极端目录把内存吃光。
const DefaultMaxEntries = 262144

type statItem struct {
	stat    proto.Stat
	expires int64 // UnixNano
}

type dirItem struct {
	entries []proto.DirEntry
	expires int64
	stored  int64 // 写入时间（UnixNano），用于判定「这条清单有多旧」
}

// Store 是并发安全的 TTL 缓存。
type Store struct {
	ttl        time.Duration
	maxEntries int

	mu    sync.RWMutex
	stats map[string]statItem
	dirs  map[string]dirItem

	hits   atomic.Int64
	misses atomic.Int64
}

// New 创建缓存。ttl <= 0 表示禁用（所有查询都 miss）。
func New(ttl time.Duration) *Store {
	return &Store{
		ttl:        ttl,
		maxEntries: DefaultMaxEntries,
		stats:      make(map[string]statItem, 1024),
		dirs:       make(map[string]dirItem, 256),
	}
}

// Key 构造缓存键。
func Key(drive byte, slashPath string) string {
	var b strings.Builder
	b.Grow(len(slashPath) + 2)
	if drive >= 'a' && drive <= 'z' {
		drive -= 'a' - 'A'
	}
	b.WriteByte(drive)
	b.WriteByte(':')
	for i := 0; i < len(slashPath); i++ {
		c := slashPath[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Enabled 报告缓存是否启用。
func (s *Store) Enabled() bool { return s.ttl > 0 }

// GetStat 读取未过期的 stat。
func (s *Store) GetStat(key string) (proto.Stat, bool) {
	if !s.Enabled() {
		return proto.Stat{}, false
	}
	now := time.Now().UnixNano()
	s.mu.RLock()
	item, ok := s.stats[key]
	s.mu.RUnlock()
	if !ok || item.expires <= now {
		s.misses.Add(1)
		return proto.Stat{}, false
	}
	s.hits.Add(1)
	return item.stat, true
}

// PutStat 写入 stat。
func (s *Store) PutStat(key string, st proto.Stat) {
	if !s.Enabled() {
		return
	}
	s.mu.Lock()
	s.stats[key] = statItem{stat: st, expires: time.Now().Add(s.ttl).UnixNano()}
	tooBig := len(s.stats)+len(s.dirs) > s.maxEntries
	s.mu.Unlock()
	if tooBig {
		s.evict()
	}
}

// GetDir 读取未过期的目录清单。
func (s *Store) GetDir(key string) ([]proto.DirEntry, bool) {
	if !s.Enabled() {
		return nil, false
	}
	now := time.Now().UnixNano()
	s.mu.RLock()
	item, ok := s.dirs[key]
	s.mu.RUnlock()
	if !ok || item.expires <= now {
		s.misses.Add(1)
		return nil, false
	}
	s.hits.Add(1)
	return item.entries, true
}

// PutDir 写入目录清单。
func (s *Store) PutDir(key string, entries []proto.DirEntry) {
	if !s.Enabled() {
		return
	}
	s.mu.Lock()
	now := time.Now()
	s.dirs[key] = dirItem{entries: entries, expires: now.Add(s.ttl).UnixNano(), stored: now.UnixNano()}
	tooBig := len(s.stats)+len(s.dirs) > s.maxEntries
	s.mu.Unlock()
	if tooBig {
		s.evict()
	}
}

// GetDirAge 与 GetDir 相同，但额外返回这条清单缓存了多少毫秒。
// 调用方用它判断「这份清单够不够新」——从旧清单推断“文件不存在”是不可靠的：
// 别的进程可能刚创建了文件而我们没看见（实测 gcc/ld 用 O_TMPFILE+linkat 就绕过了拦截）。
func (s *Store) GetDirAge(key string) ([]proto.DirEntry, int64, bool) {
	if !s.Enabled() {
		return nil, 0, false
	}
	now := time.Now().UnixNano()
	s.mu.RLock()
	item, ok := s.dirs[key]
	s.mu.RUnlock()
	if !ok || item.expires <= now {
		s.misses.Add(1)
		return nil, 0, false
	}
	s.hits.Add(1)
	return item.entries, (now - item.stored) / int64(time.Millisecond), true
}

// Invalidate 失效给定键（stat 与目录清单都删）。
func (s *Store) Invalidate(keys ...string) {
	s.mu.Lock()
	for _, k := range keys {
		delete(s.stats, k)
		delete(s.dirs, k)
	}
	s.mu.Unlock()
}

// Reset 清空全部缓存。
func (s *Store) Reset() {
	s.mu.Lock()
	s.stats = make(map[string]statItem, 1024)
	s.dirs = make(map[string]dirItem, 256)
	s.mu.Unlock()
}

// evict 先清过期项，仍然超限则整体清空。
func (s *Store) evict() {
	now := time.Now().UnixNano()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.stats {
		if v.expires <= now {
			delete(s.stats, k)
		}
	}
	for k, v := range s.dirs {
		if v.expires <= now {
			delete(s.dirs, k)
		}
	}
	if len(s.stats)+len(s.dirs) > s.maxEntries {
		s.stats = make(map[string]statItem, 1024)
		s.dirs = make(map[string]dirItem, 256)
	}
}

// Stats 返回命中/未命中与当前条目数，供 /health 使用。
func (s *Store) Stats() (hits, misses int64, entries int) {
	s.mu.RLock()
	entries = len(s.stats) + len(s.dirs)
	s.mu.RUnlock()
	return s.hits.Load(), s.misses.Load(), entries
}
