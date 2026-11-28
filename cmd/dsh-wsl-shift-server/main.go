//go:build windows

// dsh-wsl-shift-server 是 Windows 侧的 HTTP 中转服务。
//
// 它只监听回环地址，把 WSL 侧 libdshhook.so 发来的文件操作翻译成 Windows 原生 IO。
// 启动后会把实际端口与令牌写到 --state-file，供插件读取后注入 WSL。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/server"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetLogicalDrives = kernel32.NewProc("GetLogicalDrives")
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "dsh-wsl-shift-server: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen      = flag.String("listen", "127.0.0.1:0", "listen address (127.0.0.1:0 picks a random port)")
		drivesFlag  = flag.String("drives", "", "comma separated drive letters (default: all logical drives)")
		wsDrive     = flag.String("workspace-drive", "", "current session workspace drive, e.g. D")
		wsPath      = flag.String("workspace-path", "", "current session workspace path in slash form, e.g. /contribute/proj")
		cacheTTL    = flag.Duration("cache-ttl", 500*time.Millisecond, "metadata cache TTL (0 disables)")
		token       = flag.String("token", "", "shared token (generated when empty)")
		stateFile   = flag.String("state-file", "", "write listen port / token to this file after start")
		logLevel    = flag.String("log-level", "info", "debug|info|warn|error")
		idleTimeout = flag.Duration("idle-timeout", 5*time.Minute, "reclaim unused file handles after this idle time")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("dsh-wsl-shift-server 0.1.0")
		return nil
	}

	logger := newLogger(*logLevel)

	drives, err := parseDrives(*drivesFlag)
	if err != nil {
		return err
	}

	tok := *token
	if tok == "" {
		tok, err = randomToken()
		if err != nil {
			return err
		}
	}

	var wsDriveByte byte
	if *wsDrive != "" {
		d, derr := firstDriveLetter(*wsDrive)
		if derr != nil {
			return fmt.Errorf("bad --workspace-drive: %w", derr)
		}
		wsDriveByte = d
	}

	srv, err := server.New(server.Config{
		Listen:         *listen,
		Drives:         drives,
		CacheTTL:       *cacheTTL,
		Token:          tok,
		StateFile:      *stateFile,
		WorkspaceDrive: wsDriveByte,
		WorkspacePath:  *wsPath,
		IdleTimeout:    *idleTimeout,
		Logger:         logger,
	})
	if err != nil {
		return err
	}

	ln, err := srv.Listen()
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	if *stateFile != "" {
		if err := writeState(*stateFile, srv.State()); err != nil {
			_ = ln.Close()
			return fmt.Errorf("write state file: %w", err)
		}
		if err := os.Chmod(*stateFile, 0o600); err != nil {
			logger.Warn("chmod state file failed", "err", err)
		}
	}

	logger.Info("started",
		"addr", ln.Addr().String(),
		"pid", os.Getpid(),
		"drives", srv.Drives(),
		"cache_ttl_ms", cacheTTL.Milliseconds(),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		logger.Info("shutting down", "reason", "signal")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			srv.Close()
			return fmt.Errorf("serve: %w", err)
		}
	}

	srv.Close()
	if *stateFile != "" {
		_ = os.Remove(*stateFile)
	}
	logger.Info("stopped")
	return nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func randomToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("random token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func parseDrives(raw string) ([]byte, error) {
	if strings.TrimSpace(raw) == "" {
		return availableDrives(), nil
	}
	out := make([]byte, 0, 8)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		d, err := firstDriveLetter(part)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil, errors.New("no drives parsed")
	}
	return out, nil
}

func firstDriveLetter(s string) (byte, error) {
	c := s[0]
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	if c < 'A' || c > 'Z' {
		return 0, fmt.Errorf("invalid drive letter %q", s)
	}
	return c, nil
}

func availableDrives() []byte {
	r, _, _ := procGetLogicalDrives.Call()
	mask := uint32(r)
	out := make([]byte, 0, 26)
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			out = append(out, byte('A'+i))
		}
	}
	if len(out) == 0 {
		out = []byte{'C'}
	}
	return out
}

func writeState(path string, st server.State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := path
	if i := strings.LastIndexAny(dir, `\/`); i > 0 {
		dir = dir[:i]
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
