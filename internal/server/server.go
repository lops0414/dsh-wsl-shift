//go:build windows

// Package server 实现 dsh-wsl-shift 的 Windows 侧 HTTP 服务。
//
// 该服务只监听 127.0.0.1，所有请求必须带 X-DSH-Token。它把 WSL 侧 hook 发来的
// 文件操作翻译成 Windows 原生 IO（NTFS），从而绕开 WSL2 的 9P/drvfs 慢路径。
package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/cache"
	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
	"github.com/xiaoy/dsh-wsl-shift/internal/winfs"
)

// Server 是 HTTP 服务实例。
type Server struct {
	cfg     Config
	log     *slog.Logger
	meta    *cache.Store
	content *contentCache
	handles *handleTable
	watch   *watchHub
	mux     *http.ServeMux
	started time.Time
	reqSeq  atomic.Uint64
	addr    string

	mu     sync.RWMutex
	drives map[byte]struct{}
}

// New 创建服务。
func New(cfg Config) (*Server, error) {
	cfg.withDefaults()
	if cfg.Token == "" {
		return nil, errors.New("server: token must not be empty")
	}
	drives := make(map[byte]struct{}, len(cfg.Drives))
	for _, d := range cfg.Drives {
		up, err := winfs.ValidateDrive(string(d))
		if err != nil {
			return nil, fmt.Errorf("server: invalid drive %q", string(d))
		}
		drives[up] = struct{}{}
	}
	if len(drives) == 0 {
		return nil, errors.New("server: at least one drive is required")
	}
	s := &Server{
		cfg:     cfg,
		log:     cfg.Logger,
		meta:    cache.New(cfg.CacheTTL),
		content: newContentCache(cfg.ContentTTL, cfg.ContentCacheBytes),
		handles: newHandleTable(),
		mux:     http.NewServeMux(),
		started: time.Now(),
		drives:  drives,
	}
	s.watch = newWatchHub(s)
	s.routes()
	return s, nil
}

// Drives 返回升序白名单盘符。
func (s *Server) Drives() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.drives))
	for d := byte('A'); d <= 'Z'; d++ {
		if _, ok := s.drives[d]; ok {
			out = append(out, string(d))
		}
	}
	return out
}

// Handler 返回带中间件的 HTTP handler。
func (s *Server) Handler() http.Handler {
	return s.withLogging(s.withAuth(s.mux))
}

// Listen 绑定监听器并记录实际地址。
func (s *Server) Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return nil, err
	}
	s.addr = ln.Addr().String()
	return ln, nil
}

// Serve 提供服务直到监听器关闭。
func (s *Server) Serve(ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go s.handles.janitor(s.cfg.IdleTimeout)
	return srv.Serve(ln)
}

// Close 释放句柄与缓存。
func (s *Server) Close() {
	s.handles.closeAll()
	s.meta.Reset()
}

// State 生成回写文件内容。
func (s *Server) State() State {
	port := 0
	if s.addr != "" {
		if _, p, err := net.SplitHostPort(s.addr); err == nil {
			port, _ = strconv.Atoi(p)
		}
	}
	wsDrive := ""
	if s.cfg.WorkspaceDrive != 0 {
		wsDrive = string(s.cfg.WorkspaceDrive)
	}
	return State{
		Version:        proto.Version,
		Port:           port,
		PID:            os.Getpid(),
		Token:          s.cfg.Token,
		Drives:         s.Drives(),
		WorkspaceDrive: wsDrive,
		WorkspacePath:  s.cfg.WorkspacePath,
		StartedAt:      s.started.Format(time.RFC3339),
		Listen:         s.addr,
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /rpc/stat", s.handleStat)
	s.mux.HandleFunc("POST /rpc/readdir", s.handleReaddir)
	s.mux.HandleFunc("POST /rpc/listwithdata", s.handleListWithData)
	s.mux.HandleFunc("POST /rpc/open", s.handleOpen)
	s.mux.HandleFunc("POST /rpc/read", s.handleRead)
	s.mux.HandleFunc("POST /rpc/write", s.handleWrite)
	s.mux.HandleFunc("POST /rpc/close", s.handleClose)
	s.mux.HandleFunc("POST /rpc/truncate", s.handleTruncate)
	s.mux.HandleFunc("POST /rpc/mkdir", s.handleMkdir)
	s.mux.HandleFunc("POST /rpc/rmdir", s.handleRmdir)
	s.mux.HandleFunc("POST /rpc/unlink", s.handleUnlink)
	s.mux.HandleFunc("POST /rpc/rename", s.handleRename)
	s.mux.HandleFunc("POST /rpc/symlink", s.handleSymlink)
	s.mux.HandleFunc("POST /rpc/access", s.handleAccess)
	// 阶段三：ReadDirectoryChangesW → SSE。
	s.mux.HandleFunc("GET /rpc/watch", s.handleWatch)
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	want := []byte(s.cfg.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get(proto.HeaderToken))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := s.reqSeq.Add(1)
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.log.Debug("request",
			"req", id,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.written,
			"dur_us", time.Since(start).Microseconds(),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.written += int64(n)
	return n, err
}

// Flush 透传，保证 SSE（/rpc/watch）在中间件包装之后仍然能逐条推送。
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	hits, misses, entries := s.meta.Stats()
	resp := map[string]any{
		"ok":              true,
		"version":         proto.Version,
		"pid":             os.Getpid(),
		"listen":          s.addr,
		"drives":          s.Drives(),
		"workspace_drive": string(s.cfg.WorkspaceDrive),
		"workspace_path":  s.cfg.WorkspacePath,
		"uptime_s":        int(time.Since(s.started).Seconds()),
		"cache": map[string]any{
			"ttl_ms":  s.cfg.CacheTTL.Milliseconds(),
			"hits":    hits,
			"misses":  misses,
			"entries": entries,
		},
		"handles":     s.handles.count(),
		"watch_roots": s.watch.count(),
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- 参数解析 ----

func (s *Server) args(r *http.Request) (map[string]string, *proto.Error) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var raw map[string]any
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			return nil, proto.NewError(proto.ErrnoInval, "bad json body: %v", err)
		}
		out := make(map[string]string, len(raw))
		for k, v := range raw {
			out[k] = stringify(v)
		}
		return out, nil
	}
	if err := r.ParseForm(); err != nil {
		return nil, proto.NewError(proto.ErrnoInval, "bad form body: %v", err)
	}
	out := make(map[string]string, len(r.Form))
	for k := range r.Form {
		out[k] = r.Form.Get(k)
	}
	return out, nil
}

func stringify(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "1"
		}
		return "0"
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func (s *Server) need(args map[string]string, key string) (string, *proto.Error) {
	v, ok := args[key]
	if !ok || v == "" {
		return "", proto.NewError(proto.ErrnoInval, "missing %s", key)
	}
	return v, nil
}

func (s *Server) needInt(args map[string]string, key string) (int64, *proto.Error) {
	v, err := s.need(args, key)
	if err != nil {
		return 0, err
	}
	n, convErr := strconv.ParseInt(v, 10, 64)
	if convErr != nil {
		return 0, proto.NewError(proto.ErrnoInval, "bad %s: %v", key, convErr)
	}
	return n, nil
}

// resolve 校验盘符与路径，返回盘符、斜杠路径与 Windows 路径。
func (s *Server) resolve(args map[string]string) (byte, string, string, *proto.Error) {
	driveStr, perr := s.need(args, "drive")
	if perr != nil {
		return 0, "", "", perr
	}
	slashPath, perr := s.need(args, "path")
	if perr != nil {
		return 0, "", "", perr
	}
	drive, driveErr := winfs.ValidateDrive(driveStr)
	if driveErr != nil {
		return 0, "", "", proto.NewError(proto.ErrnoInval, "bad drive %q", driveStr)
	}
	s.mu.RLock()
	_, allowed := s.drives[drive]
	s.mu.RUnlock()
	if !allowed {
		return 0, "", "", proto.NewError(proto.ErrnoNoEnt, "drive %c is not allowed", drive)
	}
	if slashPath[0] != '/' {
		slashPath = "/" + slashPath
	}
	winPath, pathErr := winfs.WindowsPath(drive, slashPath)
	if pathErr != nil {
		return 0, "", "", proto.NewError(proto.ErrnoInval, "bad path: %v", pathErr)
	}
	return drive, slashPath, winPath, nil
}

func (s *Server) invalidate(drive byte, slashPaths ...string) {
	keys := make([]string, 0, len(slashPaths)*2)
	for _, p := range slashPaths {
		keys = append(keys, cache.Key(drive, p), cache.Key(drive, winfs.ParentSlashPath(p)))
	}
	s.meta.Invalidate(keys...)
}

// ---- 响应 ----

type payload struct {
	pairs []payloadPair
}

type payloadPair struct {
	key string
	val any
	raw bool
}

func newPayload() *payload { return &payload{pairs: make([]payloadPair, 0, 8)} }

func (p *payload) add(key string, val any) *payload {
	p.pairs = append(p.pairs, payloadPair{key: key, val: val})
	return p
}

func (p *payload) kvBytes() []byte {
	var b strings.Builder
	for _, pair := range p.pairs {
		b.WriteString(pair.key)
		b.WriteByte('=')
		b.WriteString(stringifyAny(pair.val))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func (p *payload) jsonMap() map[string]any {
	m := make(map[string]any, len(p.pairs))
	for _, pair := range p.pairs {
		switch v := pair.val.(type) {
		case int, int32, int64, uint32, uint64, bool:
			m[pair.key] = v
		default:
			m[pair.key] = fmt.Sprint(v)
		}
	}
	return m
}

func stringifyAny(v any) string {
	switch t := v.(type) {
	case bool:
		if t {
			return "1"
		}
		return "0"
	case string:
		return strings.NewReplacer("\r", " ", "\n", " ").Replace(t)
	default:
		return fmt.Sprint(t)
	}
}

func wantsKV(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), proto.ContentKV)
}

func (s *Server) respond(w http.ResponseWriter, r *http.Request, p *payload, perr *proto.Error) {
	if perr != nil {
		writeErr(w, r, perr)
		return
	}
	if wantsKV(r) {
		body := p.kvBytes()
		w.Header().Set("Content-Type", proto.ContentKV)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	writeJSON(w, http.StatusOK, p.jsonMap())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeErr(w http.ResponseWriter, r *http.Request, perr *proto.Error) {
	status := statusFor(perr.Errno)
	if wantsKV(r) {
		body := newPayload().add("ok", false).add("errno", int(perr.Errno)).add("msg", perr.Msg).kvBytes()
		w.Header().Set("Content-Type", proto.ContentKV)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	writeJSON(w, status, map[string]any{"ok": false, "errno": int(perr.Errno), "msg": perr.Msg})
}

func statusFor(e proto.Errno) int {
	switch e {
	case proto.ErrnoNoEnt:
		return http.StatusNotFound
	case proto.ErrnoAcces, proto.ErrnoPerm:
		return http.StatusForbidden
	case proto.ErrnoExist, proto.ErrnoNoTEmpty:
		return http.StatusConflict
	case proto.ErrnoInval, proto.ErrnoNotDir, proto.ErrnoIsDir, proto.ErrnoNameTooLong:
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}
