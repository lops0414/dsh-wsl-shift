//go:build linux

package main

// shadow.go 维护影子目录：它是 readdir 的本地物化目标。
//
// 目录真实创建，普通文件为 0 字节 0444 占位；真正的文件内容永远走 hook 的 memfd，
// 占位文件只提供“名字 + 类型 + 权限位”的形状。这样 readdir/opendir/getdents
// 全部由内核在本地完成，不需要拦截 DIR* 相关函数。

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

var (
	dirMu        sync.Mutex
	dirRefreshed = make(map[string]int64, 1024)
	// materialized 记录每个影子目录里已经建好的条目（name -> 种类：0 文件 / 1 目录 / 2 链接）。
	// 没有它，每次刷新（TTL 250ms）都要对目录里每个名字做一次 Lstat，
	// 5000 文件的仓库里这就成了最大开销。
	materialized = make(map[string]map[string]uint8, 1024)
)

// shadowPath 把盘内路径映射到影子目录路径。
func shadowPath(drive byte, slash string) string {
	if slash == "/" || slash == "" {
		return filepath.Join(cfg.shadowRoot, string(drive))
	}
	rel := strings.ReplaceAll(slash[1:], "/", string(filepath.Separator))
	return filepath.Join(cfg.shadowRoot, string(drive), rel)
}

// ensureShadowDir 确保影子目录存在，并按 TTL 刷新其内容。
func ensureShadowDir(drive byte, slash string) (string, error) {
	root := shadowPath(drive, slash)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	key := cacheKey(drive, slash)
	dirMu.Lock()
	last := dirRefreshed[key]
	dirMu.Unlock()
	if cfg.dirTTL > 0 && nowNano()-last < int64(cfg.dirTTL) {
		return root, nil
	}
	if err := refreshShadowDir(drive, slash, root); err != nil {
		// 目录不存在属于正常错误，交给打开方返回 ENOENT。
		if errnoFromErr(err) == syscall.ENOENT {
			return "", err
		}
		return "", err
	}
	dirMu.Lock()
	dirRefreshed[key] = nowNano()
	dirMu.Unlock()
	return root, nil
}

// readdirRemote 拉取远端目录条目。
func readdirRemote(drive byte, slash string) ([]proto.DirEntry, int32) {
	entries, _, errno := readdirRemoteAge(drive, slash)
	return entries, errno
}

// readdirRemoteAge 额外返回这条清单在服务端缓存了多少毫秒。
func readdirRemoteAge(drive byte, slash string) ([]proto.DirEntry, int64, int32) {
	form := formFor(drive, slash)
	data, ageMs, errno := rpcRawAge("readdir", form)
	if errno != 0 {
		return nil, 0, errno
	}
	entries, err := proto.DecodeEntries(data)
	if err != nil {
		return nil, 0, int32(proto.ErrnoIO)
	}
	return entries, ageMs, 0
}

// refreshShadowDir 用远端清单重建影子目录（创建缺失项、删除多余项）。
//
// 同时把每个条目的元数据灌进本进程的 stat 缓存：紧随其后的 N 次 fstatat/statx
// 就能全部命中本地缓存，这是 ls -l / find / git status 数量级提升的关键。
func refreshShadowDir(drive byte, slash, root string) error {
	// 只拿清单：内容预取由「该目录第一次读文件」异步触发，
	// 避免 git status / ls / find 这类纯元数据工具白读 5000 个文件。
	entries, errno := readdirRemote(drive, slash)
	if errno != 0 {
		return errnoError(errno)
	}
	dirKey := cacheKey(drive, slash)
	dirMu.Lock()
	known := materialized[dirKey]
	dirMu.Unlock()
	if known == nil {
		known = make(map[string]uint8, len(entries))
	}

	want := make(map[string]struct{}, len(entries))
	next := make(map[string]uint8, len(entries))
	for _, e := range entries {
		name := e.Name
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue // 防御：远端不应返回这类名字
		}
		isDir := proto.IsDirMode(e.Mode)
		kind := uint8(0)
		if isDir {
			kind = 1
		} else if proto.IsLinkMode(e.Mode) {
			kind = 2
		}
		want[name] = struct{}{}
		next[name] = kind
		putStatFromListing(cacheKey(drive, joinRemote(slash, name)), e.Stat())

		if was, ok := known[name]; ok && was == kind {
			continue // 已经物化过且种类没变，不必再碰文件系统
		}
		path := filepath.Join(root, name)
		isLink := proto.IsLinkMode(e.Mode)
		if isDir {
			if err := os.MkdirAll(path, 0o755); err != nil {
				return err
			}
			continue
		}
		if isLink {
			// 影子里的符号链接只需要让 readdir 报出 DT_LNK（find -type l、ls -F 依赖它），
			// 目标是相对的还是绝对的都不重要——程序读文件时走的是我们拦截的 open。
			if err := ensureShadowSymlink(path); err != nil {
				return err
			}
			continue
		}
		if err := ensurePlaceholder(path); err != nil {
			return err
		}
	}
	// 只处理「远端已删除」的条目；用差分判断，避免每次都 ReadDir 整个目录。
	if len(known) > len(want) {
		if existing, err := os.ReadDir(root); err == nil {
			for _, de := range existing {
				if _, ok := want[de.Name()]; !ok {
					_ = os.RemoveAll(filepath.Join(root, de.Name()))
					delete(next, de.Name())
				}
			}
		}
	}

	dirMu.Lock()
	materialized[dirKey] = next
	dirMu.Unlock()
	return nil
}

// ensureShadowSymlink 在影子树里放一个悬空符号链接（只为让 d_type 正确）。
func ensureShadowSymlink(path string) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return os.Symlink(".dsh-shadow-link", path)
}

// ensurePlaceholder 创建一个 0 字节 0444 占位文件；类型冲突时先删再建。
func ensurePlaceholder(path string) error {
	fi, err := os.Lstat(path)
	if err == nil {
		if !fi.IsDir() {
			return nil
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o444)
	if err != nil {
		return err
	}
	return f.Close()
}

// shadowMkdir 在影子树里补一个目录。
func shadowMkdir(drive byte, slash string) {
	_ = os.MkdirAll(shadowPath(drive, slash), 0o755)
	invalidateDirTTL(drive, slash)
}

// shadowRemove 删除影子树里的路径（文件或目录）。
func shadowRemove(drive byte, slash string) {
	_ = os.RemoveAll(shadowPath(drive, slash))
	invalidateDirTTL(drive, slash)
}

// shadowRename 同步影子树里的重命名。
func shadowRename(drive byte, fromSlash, toSlash string) {
	from := shadowPath(drive, fromSlash)
	to := shadowPath(drive, toSlash)
	if _, err := os.Lstat(from); err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(to), 0o755)
	_ = os.Rename(from, to)
	invalidateDirTTL(drive, fromSlash)
	invalidateDirTTL(drive, toSlash)
}

func invalidateDirTTL(drive byte, slash string) {
	key := cacheKey(drive, slash)
	dirMu.Lock()
	delete(dirRefreshed, key)
	delete(materialized, key)
	dirMu.Unlock()
}

// joinRemote 拼接盘内路径。
func joinRemote(dir, name string) string {
	if dir == "/" || dir == "" {
		return "/" + name
	}
	return dir + "/" + name
}

func formFor(drive byte, slash string) map[string][]string {
	return map[string][]string{
		"drive": {string(drive)},
		"path":  {slash},
	}
}

// errnoError 把 errno 包装成带编号的错误，便于日志。
func errnoError(errno int32) error {
	if errno == 0 {
		return nil
	}
	return &hookError{errno: errno}
}

type hookError struct{ errno int32 }

func (e *hookError) Error() string {
	return "dsh-wsl-shift errno " + strconv.FormatInt(int64(e.errno), 10)
}

// shadowStats 返回影子根下的条目数，供 doctor 诊断。
func shadowStats() (dirs, files int) {
	root := cfg.shadowRoot
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			dirs++
		} else {
			files++
		}
		return nil
	})
	return dirs, files
}
