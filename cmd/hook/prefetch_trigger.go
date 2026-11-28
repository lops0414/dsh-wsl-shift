//go:build linux

package main

// prefetch.go —— 目录内容预取。
//
// 策略（实测调出来的）：
//   - 纯元数据工具（git status / ls / find）只读目录清单，绝不预取内容；
//   - 逐文件读取的工具（rg / grep）在**某目录里第一次真正打开文件**时，
//     一次性把该目录的小文件内容拉回来，后续同目录的打开全部本地命中（~6µs/文件）。
//
// 为什么是同步：异步版在单线程遍历（rg -j1）里来不及完成，100 个文件仍各走
// 2 次 RPC；同步版把「每目录一次 2~8ms」换成「每文件 6µs」，实测 rg -j1 从
// 6.2s 降到 ~0.4s。同一目录的并发预取用 per-key 互斥去重。

import (
	"sync"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

var (
	prefetchMu    sync.Mutex
	prefetchDone  = make(map[string]int64, 256)
	prefetchLocks = make(map[string]*sync.Mutex, 256)
)

// prefetchDirSync 确保某个目录的小文件内容已在内容缓存里（幂等、去重）。
func prefetchDirSync(drive byte, slash string) {
	if cfg.prefetchMaxFile <= 0 || cfg.listTTL <= 0 {
		return
	}
	key := cacheKey(drive, slash)

	prefetchMu.Lock()
	if at, ok := prefetchDone[key]; ok && nowNano()-at < int64(cfg.listTTL) {
		prefetchMu.Unlock()
		return
	}
	lock := prefetchLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		prefetchLocks[key] = lock
	}
	prefetchMu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	// 双检：等锁期间可能已有别的线程拉过。
	prefetchMu.Lock()
	if at, ok := prefetchDone[key]; ok && nowNano()-at < int64(cfg.listTTL) {
		prefetchMu.Unlock()
		return
	}
	prefetchMu.Unlock()

	entries, blobs, errno := listWithData(drive, slash)
	if errno != 0 {
		return // 预取失败不影响正确性：退回逐个 RPC
	}
	for name, data := range blobs {
		putContent(drive, joinRemote(slash, name), data, mtimeOf(entries, name))
	}
	for _, e := range entries {
		putStatFromListing(cacheKey(drive, joinRemote(slash, e.Name)), e.Stat())
	}

	prefetchMu.Lock()
	prefetchDone[key] = nowNano()
	prefetchMu.Unlock()
}

// mtimeOf 从清单里查某条目的 mtime（找不到返回 0，表示不参与 racy 判断）。
func mtimeOf(entries []proto.DirEntry, name string) int64 {
	for i := range entries {
		if entries[i].Name == name {
			return entries[i].MtimeNs
		}
	}
	return 0
}

// 保证 proto 在本文件被引用。
var _ = proto.ModeReg
