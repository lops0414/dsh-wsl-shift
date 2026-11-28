//go:build !windows

package cache

import (
	"testing"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

// 回归测试：写操作后必须让父目录清单失效，否则 readdir 会返回过期结果
// （实测 gcc 生成文件后紧跟 ls 看不到输出文件就是这个原因）。
func TestInvalidateDropsDirListing(t *testing.T) {
	s := New(500 * time.Millisecond)
	dir := cacheDirKey('D', "/contribute/proj")
	s.PutDir(dir, []proto.DirEntry{{Name: "a.txt", Mode: 0o100644, Size: 1}})
	if _, ok := s.GetDir(dir); !ok {
		t.Fatal("刚写入的清单应该命中")
	}

	// 模拟 handleOpen/handleRename 的失效方式：文件路径 + 父目录。
	file := Key('D', "/contribute/proj/b.txt")
	parent := Key('D', "/contribute/proj")
	if file == dir || parent != dir {
		t.Fatalf("键不一致：dir=%q parent=%q (file=%q)", dir, parent, file)
	}
	s.Invalidate(file, parent)
	if _, ok := s.GetDir(dir); ok {
		t.Fatal("失效后不应再命中目录清单")
	}
}

func cacheDirKey(drive byte, p string) string { return Key(drive, p) }
