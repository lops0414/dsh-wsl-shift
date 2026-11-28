//go:build windows

package server

import (
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// handleEntry 是一个远端打开的 Windows 文件句柄。
type handleEntry struct {
	file      *os.File
	drive     byte
	slashPath string
	lastUsed  atomic.Int64
}

func (h *handleEntry) touch() { h.lastUsed.Store(time.Now().UnixNano()) }

// handleTable 是 handle_id → 打开文件 的映射。
type handleTable struct {
	mu   sync.Mutex
	next uint64
	m    map[uint64]*handleEntry
}

func newHandleTable() *handleTable {
	return &handleTable{m: make(map[uint64]*handleEntry, 64)}
}

func (t *handleTable) add(f *os.File, drive byte, slashPath string) uint64 {
	t.mu.Lock()
	t.next++
	id := t.next
	e := &handleEntry{file: f, drive: drive, slashPath: slashPath}
	e.touch()
	t.m[id] = e
	t.mu.Unlock()
	return id
}

func (t *handleTable) get(id uint64) (*handleEntry, bool) {
	t.mu.Lock()
	e, ok := t.m[id]
	t.mu.Unlock()
	if ok {
		e.touch()
	}
	return e, ok
}

func (t *handleTable) remove(id uint64) (*handleEntry, bool) {
	t.mu.Lock()
	e, ok := t.m[id]
	delete(t.m, id)
	t.mu.Unlock()
	return e, ok
}

func (t *handleTable) count() int {
	t.mu.Lock()
	n := len(t.m)
	t.mu.Unlock()
	return n
}

// janitor 周期性回收长时间未使用的句柄，避免客户端崩溃后句柄泄漏。
func (t *handleTable) janitor(idle time.Duration) {
	if idle <= 0 {
		return
	}
	tick := time.NewTicker(idle / 5)
	defer tick.Stop()
	for range tick.C {
		cutoff := time.Now().Add(-idle).UnixNano()
		var expired []*handleEntry
		t.mu.Lock()
		for id, e := range t.m {
			if e.lastUsed.Load() < cutoff {
				delete(t.m, id)
				expired = append(expired, e)
			}
		}
		t.mu.Unlock()
		for _, e := range expired {
			_ = e.file.Close()
		}
	}
}

func (t *handleTable) closeAll() {
	t.mu.Lock()
	entries := make([]*handleEntry, 0, len(t.m))
	for id, e := range t.m {
		delete(t.m, id)
		entries = append(entries, e)
	}
	t.mu.Unlock()
	for _, e := range entries {
		_ = e.file.Close()
	}
}
