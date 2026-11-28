//go:build windows

// Package server 实现 dsh-wsl-shift 的 Windows 侧 HTTP 服务。
//
// 该服务只监听 127.0.0.1，所有请求必须带 X-DSH-Token。它把 WSL 侧 hook 发来的
// 文件操作翻译成 Windows 原生 IO（NTFS），从而绕开 WSL2 的 9P/drvfs 慢路径。
package server

import (
	"log/slog"
	"time"
)

// Config 是服务启动配置。
type Config struct {
	// Listen 是监听地址，例如 127.0.0.1:0（0 表示随机端口）。
	Listen string
	// Drives 是可访问的盘符白名单（大写字母）。
	Drives []byte
	// CacheTTL 是元数据缓存的 TTL，<=0 表示禁用缓存。
	CacheTTL time.Duration
	// Token 是请求鉴权令牌。
	Token string
	// StateFile 是启动后回写实际端口/令牌的文件路径（可为空）。
	StateFile string
	// WorkspaceDrive / WorkspacePath 记录当前会话工作区，供 /health 与日志使用。
	WorkspaceDrive byte
	WorkspacePath  string
	// IdleTimeout 是文件句柄的空闲回收时间。
	IdleTimeout time.Duration
	// Logger 是结构化日志器。
	Logger *slog.Logger
	// MaxUpload 是单次 write 请求体的上限。
	MaxUpload int64
	// ContentTTL 是服务端小文件内容缓存的 TTL（0 表示关闭）。
	ContentTTL time.Duration
	// ContentCacheBytes 是内容缓存的总字节上限。
	ContentCacheBytes int64
}

// State 是回写到 StateFile 的内容，插件据此拿到端口与令牌。
type State struct {
	Version        int      `json:"version"`
	Port           int      `json:"port"`
	PID            int      `json:"pid"`
	Token          string   `json:"token"`
	Drives         []string `json:"drives"`
	WorkspaceDrive string   `json:"workspace_drive"`
	WorkspacePath  string   `json:"workspace_path"`
	StartedAt      string   `json:"started_at"`
	Listen         string   `json:"listen"`
}

func (c *Config) withDefaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	if c.CacheTTL == 0 {
		c.CacheTTL = 500 * time.Millisecond
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = 5 * time.Minute
	}
	if c.MaxUpload <= 0 {
		c.MaxUpload = 64 << 20
	}
	if c.ContentTTL == 0 {
		c.ContentTTL = 10 * time.Second
	}
	if c.ContentCacheBytes <= 0 {
		c.ContentCacheBytes = 128 << 20
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}
