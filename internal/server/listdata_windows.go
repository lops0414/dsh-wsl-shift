//go:build windows

package server

import (
	"encoding/binary"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"net/http"

	"github.com/xiaoy/dsh-wsl-shift/internal/cache"
	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"github.com/xiaoy/dsh-wsl-shift/internal/winfs"
)

// handleListWithData 是 /rpc/listwithdata：一次 RPC 返回「目录清单 + 小文件内容」。
//
// 动机：rg/grep 这类工具逐文件 open+read，每个文件 2~3 次 RPC，与 9P 同级成本，
// 加速比只有 1x。把目录里的小文件内容随清单一起带回来（一次 RPC 覆盖整目录），
// 后续 open 就能纯本地命中。
//
// 二进制帧（小端）：
//
//	u32 count
//	repeat count 次：
//	  u32 nameLen
//	  u32 mode
//	  i64 size
//	  i64 mtimeNs
//	  u64 ino
//	  u32 dataLen      (0 表示不预取内容)
//	  name  bytes
//	  data  bytes
func (s *Server) handleListWithData(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	drive, slashPath, winPath, perr := s.resolve(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}

	maxFile := int64(64 << 10)
	if raw, ok := args["maxfile"]; ok && raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			maxFile = v
		}
	}
	budget := int64(8 << 20)
	if raw, ok := args["budget"]; ok && raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			budget = v
		}
	}

	key := cache.Key(drive, slashPath)
	entries, ok := s.meta.GetDir(key)
	if !ok {
		var err error
		entries, err = readDir(winPath, drive, slashPath)
		if err != nil {
			writeErr(w, r, errnoError(err, "listwithdata"))
			return
		}
		s.meta.PutDir(key, entries)
		for _, e := range entries {
			s.meta.PutStat(cache.Key(drive, joinSlash(slashPath, e.Name)), e.Stat())
		}
	}

	// 预算内、非目录、大小合适的文件才带内容。
	type blob struct {
		name string
		data []byte
	}
	blobs := make(map[string][]byte, len(entries))
	var candidates []proto.DirEntry
	var used int64
	for _, e := range entries {
		if proto.IsDirMode(e.Mode) || e.Size <= 0 || e.Size > maxFile {
			continue
		}
		if used+e.Size > budget {
			continue
		}
		if strings.ContainsAny(e.Name, `/\`) {
			continue
		}
		candidates = append(candidates, e)
		used += e.Size
	}

	// 并发读 + 服务端内容缓存：
	//   - 单目录 100 个小文件串行读要 7ms+（NTFS 每文件一次 open/read/close），
	//     16 路并发后通常降到 1~2ms；
	//   - 命中内容缓存时连 NTFS 都不碰（重复 grep 的主路径）。
	type result struct {
		name string
		data []byte
	}
	results := make(chan result, len(candidates))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, e := range candidates {
		if cached, ok := s.content.Get(drive, joinSlash(slashPath, e.Name), e.Size, e.MtimeNs); ok {
			blobs[e.Name] = cached
			continue
		}
		wg.Add(1)
		go func(e proto.DirEntry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			data, err := os.ReadFile(winPath + `\` + e.Name)
			if err != nil || int64(len(data)) != e.Size {
				return // 读失败或期间被改动：跳过内容，仍保留清单。
			}
			s.content.Put(drive, joinSlash(slashPath, e.Name), data, e.Size, e.MtimeNs)
			results <- result{name: e.Name, data: data}
		}(e)
	}
	wg.Wait()
	close(results)
	for r := range results {
		blobs[r.name] = r.data
	}

	var body []byte
	body = binary.LittleEndian.AppendUint32(body, uint32(len(entries)))
	for _, e := range entries {
		data := blobs[e.Name]
		body = binary.LittleEndian.AppendUint32(body, uint32(len(e.Name)))
		body = binary.LittleEndian.AppendUint32(body, e.Mode)
		body = binary.LittleEndian.AppendUint64(body, uint64(e.Size))
		body = binary.LittleEndian.AppendUint64(body, uint64(e.MtimeNs))
		body = binary.LittleEndian.AppendUint64(body, e.Ino)
		body = binary.LittleEndian.AppendUint32(body, uint32(len(data)))
		body = append(body, e.Name...)
		body = append(body, data...)
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("X-DSH-Entries", strconv.Itoa(len(entries)))
	w.Header().Set("X-DSH-Bytes", strconv.FormatInt(used, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, strings.NewReader(string(body)))
}

// 编译期确认 winfs 仍被引用（路径校验在 resolve 内完成）。
var _ = winfs.ValidateDrive
