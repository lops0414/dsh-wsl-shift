//go:build linux

package main

// prefetch.go 实现「目录清单 + 小文件内容」的一次性拉取与进程内内容缓存。
//
// 背景：rg/grep 逐文件 open+read，每个文件 2~3 次 RPC，与 9P 成本同级，
// 加速比只有 1x。把目录里的小文件内容随清单一起带回来（一次 RPC 覆盖整目录），
// 之后 open 纯本地命中，内容型遍历才能出现数量级提升。
//
// 正确性：内容缓存与 stat 缓存使用同一套 TTL 语义；任何写操作（write/truncate/
// rename/unlink/mkdir）都会让对应路径的内容失效。只用只读打开，写语义完全不受影响。

import (
	"encoding/binary"
	"time"
	"net/url"
	"sync"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// 内容缓存上限（单进程）。超过就整体清空（简单、可预测）。
const defaultContentCap = int64(64 << 20)

// racerWindow：mtime 落在“刚刚”范围内的文件不进内容缓存，
// 避免把正在被写入的内容当成稳定内容缓存起来（宁可慢，不可错）。
const racerWindow = int64(100 * time.Millisecond)

type contentItem struct {
	data []byte
	exp  int64
}

var (
	contentMu    sync.RWMutex
	contentCache = make(map[string]contentItem, 256)
	contentBytes int64
)

func contentCap() int64 {
	if cfg.contentCap > 0 {
		return cfg.contentCap
	}
	return defaultContentCap
}

func cachedContent(drive byte, slash string) ([]byte, bool) {
	if cfg.contentTTL <= 0 {
		return nil, false
	}
	contentMu.RLock()
	item, ok := contentCache[cacheKey(drive, slash)]
	contentMu.RUnlock()
	if !ok || item.exp <= nowNano() {
		bump(&contentMiss)
		return nil, false
	}
	bump(&contentHit)
	return item.data, true
}

func putContent(drive byte, slash string, data []byte, mtimeNs int64) {
	if cfg.contentTTL <= 0 || len(data) == 0 {
		return
	}
	now := nowNano()
	// racy 保护（对齐 git 的 racy-clean 规则）：文件在「刚被读过」的瞬间
	// mtime 仍然很新，说明可能正被别的进程改写，内容不进缓存。
	if mtimeNs > 0 && now-mtimeNs < int64(racerWindow) {
		return
	}
	contentMu.Lock()
	if contentBytes+int64(len(data)) > contentCap() {
		// 超上限：整体清空，避免复杂 LRU 与随之而来的锁争用。
		contentCache = make(map[string]contentItem, 256)
		contentBytes = 0
	}
	contentCache[cacheKey(drive, slash)] = contentItem{data: data, exp: now + int64(cfg.contentTTL)}
	contentBytes += int64(len(data))
	contentMu.Unlock()
}

func dropContent(drive byte, slash string) {
	contentMu.Lock()
	key := cacheKey(drive, slash)
	if item, ok := contentCache[key]; ok {
		contentBytes -= int64(len(item.data))
		delete(contentCache, key)
	}
	contentMu.Unlock()
}

// listWithData 拉取「清单 + 小文件内容」，返回条目与内容表。
func listWithData(drive byte, slash string) ([]proto.DirEntry, map[string][]byte, int32) {
	form := url.Values{}
	form.Set("drive", string(drive))
	form.Set("path", slash)
	form.Set("maxfile", itoa64(cfg.prefetchMaxFile))
	form.Set("budget", itoa64(cfg.prefetchBudget))
	data, errno := rpcRaw("listwithdata", form)
	if errno != 0 {
		return nil, nil, errno
	}
	return decodeListWithData(data)
}

// decodeListWithData 解析服务端的二进制帧。
func decodeListWithData(b []byte) ([]proto.DirEntry, map[string][]byte, int32) {
	if len(b) < 4 {
		return nil, nil, int32(proto.ErrnoIO)
	}
	count := int(binary.LittleEndian.Uint32(b[:4]))
	b = b[4:]
	entries := make([]proto.DirEntry, 0, count)
	blobs := make(map[string][]byte, count)
	for i := 0; i < count; i++ {
		if len(b) < 4 {
			return nil, nil, int32(proto.ErrnoIO)
		}
		nameLen := int(binary.LittleEndian.Uint32(b[:4]))
		if len(b) < 4+4+8+8+8+4+nameLen {
			return nil, nil, int32(proto.ErrnoIO)
		}
		mode := binary.LittleEndian.Uint32(b[4:8])
		size := int64(binary.LittleEndian.Uint64(b[8:16]))
		mtime := int64(binary.LittleEndian.Uint64(b[16:24]))
		ino := binary.LittleEndian.Uint64(b[24:32])
		dataLen := int(binary.LittleEndian.Uint32(b[32:36]))
		if len(b) < 36+nameLen+dataLen {
			return nil, nil, int32(proto.ErrnoIO)
		}
		name := string(b[36 : 36+nameLen])
		var content []byte
		if dataLen > 0 {
			content = b[36+nameLen : 36+nameLen+dataLen]
		}
		b = b[36+nameLen+dataLen:]
		entries = append(entries, proto.DirEntry{Name: name, Mode: mode, Size: size, MtimeNs: mtime, Ino: ino})
		if dataLen > 0 {
			blobs[name] = content
		}
	}
	return entries, blobs, 0
}
