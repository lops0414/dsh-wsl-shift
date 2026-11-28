//go:build windows

package server

import (
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/xiaoy/dsh-wsl-shift/internal/cache"
	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"github.com/xiaoy/dsh-wsl-shift/internal/winfs"
)

var bufPool = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

func statPayload(st proto.Stat) *payload {
	return newPayload().
		add("ok", true).
		add("mode", st.Mode).
		add("size", st.Size).
		add("mtime_ns", st.MtimeNs).
		add("atime_ns", st.AtimeNs).
		add("ctime_ns", st.CtimeNs).
		add("ino", st.Ino).
		add("is_dir", st.IsDir).
		add("is_link", st.IsLink)
}

func (s *Server) handleStat(w http.ResponseWriter, r *http.Request) {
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
	key := cache.Key(drive, slashPath)
	if st, ok := s.meta.GetStat(key); ok {
		s.respond(w, r, statPayload(st), nil)
		return
	}
	fi, err := os.Lstat(winPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "stat"))
		return
	}
	st := winfs.StatFromFileInfo(fi, drive, slashPath)
	s.meta.PutStat(key, st)
	s.respond(w, r, statPayload(st), nil)
}

func (s *Server) handleReaddir(w http.ResponseWriter, r *http.Request) {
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
	key := cache.Key(drive, slashPath)
	entries, ageMs, ok := s.meta.GetDirAge(key)
	if !ok {
		var err error
		entries, err = readDir(winPath, drive, slashPath)
		if err != nil {
			writeErr(w, r, errnoError(err, "readdir"))
			return
		}
		s.meta.PutDir(key, entries)
		// 目录清单本身就是元数据：顺手填充 stat 缓存，后续逐条 stat 可直接命中。
		// atime/ctime 用 mtime 占位（清单拿不到可信的访问时间），TTL 内可接受。
		for _, e := range entries {
			s.meta.PutStat(cache.Key(drive, joinSlash(slashPath, e.Name)), e.Stat())
		}
	}
	if wantsKV(r) {
		body := proto.EncodeEntriesKV(entries)
		// 告诉客户端这条清单缓存了多久：客户端据此判断能否用它推断“文件不存在”。
		w.Header().Set("X-DSH-Age-Ms", strconv.FormatInt(ageMs, 10))
		w.Header().Set("Content-Type", proto.ContentKV)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	type jsonEntry struct {
		Name    string `json:"name"`
		Mode    uint32 `json:"mode"`
		Size    int64  `json:"size"`
		MtimeNs int64  `json:"mtime_ns"`
		Ino     uint64 `json:"ino"`
	}
	out := make([]jsonEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, jsonEntry{Name: e.Name, Mode: e.Mode, Size: e.Size, MtimeNs: e.MtimeNs, Ino: e.Ino})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "age_ms": ageMs, "entries": out})
}

func joinSlash(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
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
	flagsRaw, perr := s.needInt(args, "flags")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	flags := int32(flagsRaw)
	modeRaw := int64(0o666)
	if raw, ok := args["mode"]; ok && raw != "" {
		modeRaw, _ = strconv.ParseInt(raw, 10, 32)
	}

	if proto.NoFollow(flags) {
		if fi, err := os.Lstat(winPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			writeErr(w, r, proto.NewError(proto.ErrnoLoop, "symlink not followed: %s", slashPath))
			return
		}
	}

	goFlags := 0
	switch flags & proto.O_ACCMODE {
	case proto.O_WRONLY:
		// 客户端需要先读回旧内容再本地追加/截断，因此服务端句柄统一按读写打开。
		// 这是内部句柄，不会把额外权限暴露给 WSL（WSL 侧仍然只拿到 memfd）。
		goFlags = os.O_RDWR
	case proto.O_RDWR:
		goFlags = os.O_RDWR
	default:
		goFlags = os.O_RDONLY
	}
	if proto.Creates(flags) {
		goFlags |= os.O_CREATE
	}
	if flags&proto.O_EXCL != 0 {
		goFlags |= os.O_EXCL
	}
	if proto.Truncates(flags) {
		goFlags |= os.O_TRUNC
	}
	// 注意：服务端句柄一律不用 O_APPEND。
	// 追加语义由 WSL 侧在 memfd 上实现（fcntl F_SETFL O_APPEND），
	// 服务端只做定位写；Go 的 os.File 在 O_APPEND 模式下禁止 WriteAt
	// （errWriteAtInAppendMode），会把每次写回都变成 EIO。

	// 用带 FILE_SHARE_DELETE 的打开方式：否则服务端句柄会挡住 git 等程序的
	// unlink/rename（`.git/HEAD.lock` 上实测会报 Device or resource busy）。
	f, err := openFileShared(winPath, goFlags, os.FileMode(modeRaw&0o777))
	if err != nil {
		writeErr(w, r, errnoError(err, "open"))
		return
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		writeErr(w, r, errnoError(err, "open.stat"))
		return
	}
	if fi.IsDir() {
		_ = f.Close()
		if !proto.IsDirOnly(flags) {
			writeErr(w, r, proto.NewError(proto.ErrnoIsDir, "is a directory: %s", slashPath))
			return
		}
		st := winfs.StatFromFileInfo(fi, drive, slashPath)
		s.respond(w, r, newPayload().add("ok", true).add("is_dir", true).add("size", 0).
			add("mode", st.Mode).add("mtime_ns", st.MtimeNs).add("ino", st.Ino), nil)
		return
	}
	if proto.IsDirOnly(flags) {
		_ = f.Close()
		writeErr(w, r, proto.NewError(proto.ErrnoNotDir, "not a directory: %s", slashPath))
		return
	}

	id := s.handles.add(f, drive, slashPath)
	st := winfs.StatFromFileInfo(fi, drive, slashPath)
	s.invalidate(drive, slashPath)
	s.meta.PutStat(cache.Key(drive, slashPath), st)
	s.log.Debug("open", "drive", string(drive), "path", slashPath, "flags", flags, "handle", id)
	s.respond(w, r, newPayload().add("ok", true).add("is_dir", false).
		add("handle", strconv.FormatUint(id, 16)).
		add("size", st.Size).add("mode", st.Mode).
		add("mtime_ns", st.MtimeNs).add("ino", st.Ino), nil)
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	entry, perr := s.lookupHandle(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	offset, perr := s.needInt(args, "offset")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	length, perr := s.needInt(args, "length")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if offset < 0 {
		offset = 0
	}
	fi, err := entry.file.Stat()
	if err != nil {
		writeErr(w, r, errnoError(err, "read.stat"))
		return
	}
	size := fi.Size()
	if offset >= size || length <= 0 {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	if offset+length > size {
		length = size - offset
	}
	bufPtr := bufPool.Get().(*[]byte)
	defer bufPool.Put(bufPtr)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusOK)
	section := io.NewSectionReader(entry.file, offset, length)
	_, _ = io.CopyBuffer(w, section, *bufPtr)
}

func (s *Server) handleWrite(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	entry, perr := s.lookupHandle(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	offset, perr := s.needInt(args, "offset")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if offset < 0 {
		offset = 0
	}
	if r.ContentLength > s.cfg.MaxUpload {
		writeErr(w, r, proto.NewError(proto.ErrnoInval, "body too large: %d", r.ContentLength))
		return
	}
	bufPtr := bufPool.Get().(*[]byte)
	defer bufPool.Put(bufPtr)
	buf := *bufPtr
	var written int64
	pos := offset
	for {
		n, readErr := r.Body.Read(buf)
		if n > 0 {
			if _, err := entry.file.WriteAt(buf[:n], pos); err != nil {
				writeErr(w, r, errnoError(err, "write"))
				return
			}
			pos += int64(n)
			written += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			writeErr(w, r, errnoError(readErr, "write.body"))
			return
		}
	}
	if truncate, _ := args["truncate"]; truncate == "1" {
		if err := entry.file.Truncate(pos); err != nil {
			writeErr(w, r, errnoError(err, "write.truncate"))
			return
		}
	}
	s.invalidate(entry.drive, entry.slashPath)
	s.respond(w, r, newPayload().add("ok", true).add("written", written), nil)
}

func (s *Server) handleClose(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	id, parseErr := handleID(args)
	if parseErr != nil {
		writeErr(w, r, parseErr)
		return
	}
	entry, ok := s.handles.remove(id)
	if !ok {
		// 已经关过或句柄过期：对 close 幂等返回成功。
		s.respond(w, r, newPayload().add("ok", true), nil)
		return
	}
	err := entry.file.Close()
	s.invalidate(entry.drive, entry.slashPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "close"))
		return
	}
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleTruncate(w http.ResponseWriter, r *http.Request) {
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
	size, perr := s.needInt(args, "size")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if err := os.Truncate(winPath, size); err != nil {
		writeErr(w, r, errnoError(err, "truncate"))
		return
	}
	s.invalidate(drive, slashPath)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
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
	if err := os.Mkdir(winPath, 0o777); err != nil {
		writeErr(w, r, errnoError(err, "mkdir"))
		return
	}
	s.invalidate(drive, slashPath)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleRmdir(w http.ResponseWriter, r *http.Request) {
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
	fi, err := os.Lstat(winPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "rmdir.stat"))
		return
	}
	if !fi.IsDir() {
		writeErr(w, r, proto.NewError(proto.ErrnoNotDir, "not a directory: %s", slashPath))
		return
	}
	if err := os.Remove(winPath); err != nil {
		writeErr(w, r, errnoError(err, "rmdir"))
		return
	}
	s.invalidate(drive, slashPath)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleUnlink(w http.ResponseWriter, r *http.Request) {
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
	fi, err := os.Lstat(winPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "unlink.stat"))
		return
	}
	if fi.IsDir() {
		writeErr(w, r, proto.NewError(proto.ErrnoIsDir, "is a directory: %s", slashPath))
		return
	}
	if err := os.Remove(winPath); err != nil {
		writeErr(w, r, errnoError(err, "unlink"))
		return
	}
	s.invalidate(drive, slashPath)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

// handleSymlink 是 POST /rpc/symlink：在远端创建 WSL 兼容的符号链接。
// 请求：drive, path（链接自身）, target（链接目标，可为相对路径）
func (s *Server) handleSymlink(w http.ResponseWriter, r *http.Request) {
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
	target, perr := s.need(args, "target")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if err := createLXSymlink(winPath, target); err != nil {
		writeErr(w, r, errnoError(err, "symlink"))
		return
	}
	s.invalidate(drive, slashPath)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	drive, fromSlash, fromWin, perr := s.resolve(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	toSlash, perr := s.need(args, "to")
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if toSlash[0] != '/' {
		toSlash = "/" + toSlash
	}
	toWin, pathErr := winfs.WindowsPath(drive, toSlash)
	if pathErr != nil {
		writeErr(w, r, proto.NewError(proto.ErrnoInval, "bad target: %v", pathErr))
		return
	}
	if err := os.Rename(fromWin, toWin); err != nil {
		// Windows 的 Rename 不会覆盖已存在的目标；POSIX 语义要求覆盖，这里补一次。
		if fi, statErr := os.Lstat(toWin); statErr == nil {
			if fi.IsDir() {
				writeErr(w, r, proto.NewError(proto.ErrnoNoTEmpty, "rename: target directory exists: %s", toSlash))
				return
			}
			if removeErr := os.Remove(toWin); removeErr != nil {
				writeErr(w, r, errnoError(err, "rename.replace"))
				return
			}
			if retryErr := os.Rename(fromWin, toWin); retryErr != nil {
				writeErr(w, r, errnoError(retryErr, "rename"))
				return
			}
		} else {
			writeErr(w, r, errnoError(err, "rename"))
			return
		}
	}
	s.invalidate(drive, fromSlash, toSlash)
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func (s *Server) handleAccess(w http.ResponseWriter, r *http.Request) {
	args, perr := s.args(r)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	_, _, winPath, perr := s.resolve(args)
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	mode := int64(0)
	if raw, ok := args["mode"]; ok && raw != "" {
		mode, _ = strconv.ParseInt(raw, 10, 32)
	}
	fi, err := os.Lstat(winPath)
	if err != nil {
		writeErr(w, r, errnoError(err, "access"))
		return
	}
	const wOK = 2
	if mode&wOK != 0 && fi.Mode().Perm()&0o222 == 0 {
		writeErr(w, r, proto.NewError(proto.ErrnoAcces, "read-only: %s", args["path"]))
		return
	}
	s.respond(w, r, newPayload().add("ok", true), nil)
}

func handleID(args map[string]string) (uint64, *proto.Error) {
	raw, ok := args["handle"]
	if !ok || raw == "" {
		return 0, proto.NewError(proto.ErrnoInval, "missing handle")
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(raw, "0x"), 16, 64)
	if err != nil || id == 0 {
		return 0, proto.NewError(proto.ErrnoInval, "bad handle %q", raw)
	}
	return id, nil
}

func (s *Server) lookupHandle(args map[string]string) (*handleEntry, *proto.Error) {
	id, perr := handleID(args)
	if perr != nil {
		return nil, perr
	}
	entry, ok := s.handles.get(id)
	if !ok {
		return nil, proto.NewError(proto.ErrnoBadF, "unknown handle %s", args["handle"])
	}
	return entry, nil
}
