#!/usr/bin/env bash
# WSL 侧 e2e 断言。由 scripts/e2e.ps1 调用，需要：
#   DSH_SHIFT_ENDPOINT / DSH_SHIFT_TOKEN 已导出，libdshhook.so 已装到 ~/.dsh-wsl-shift/lib/
set -uo pipefail

if [ -z "${DSH_SHIFT_ENDPOINT:-}" ] || [ -z "${DSH_SHIFT_TOKEN:-}" ]; then
  if [ ! -f "$HOME/.dsh-wsl-shift/config.json" ]; then
    echo "需要 DSH_SHIFT_ENDPOINT/DSH_SHIFT_TOKEN，或 ~/.dsh-wsl-shift/config.json" >&2
    exit 1
  fi
fi

LIB="$HOME/.dsh-wsl-shift/lib/libdshhook.so"
if [ ! -f "$LIB" ]; then
  echo "缺少 $LIB" >&2
  exit 1
fi

WORK="${DSH_SHIFT_E2E_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}/.e2e-tmp"
if [ ! -d "$(dirname "$WORK")" ]; then
  echo "仓库路径不可用：$WORK" >&2
  exit 1
fi
rm -rf "$WORK"
mkdir -p "$WORK"

export LD_PRELOAD="$LIB"
pass=0
fail=0

check() {
  local name="$1"
  shift
  if "$@"; then
    pass=$((pass + 1))
    echo "  ok   $name"
  else
    fail=$((fail + 1))
    echo "  FAIL $name"
  fi
}

echo "[1] 写入 / 读取 / 追加"
echo "hello-hook" > "$WORK/a.txt"
check "内容落盘" bash -c "[ \"\$(cat '$WORK/a.txt')\" = 'hello-hook' ]"
echo "second-line" >> "$WORK/a.txt"
check "追加生效" bash -c "[ \"\$(wc -l < '$WORK/a.txt')\" -eq 2 ]"
SIZE=$(stat -c %s "$WORK/a.txt")
check "stat 大小（实际 $SIZE）" test "$SIZE" = 23
MODE=$(stat -c %a "$WORK/a.txt")
check "stat 权限（实际 $MODE）" test "$MODE" = 644

echo "[2] 目录与命名空间"
mkdir -p "$WORK/dir"
check "mkdir" test -d "$WORK/dir"
echo x > "$WORK/dir/x.txt"
check "rename" bash -c "mv '$WORK/dir/x.txt' '$WORK/dir/y.txt' && [ -f '$WORK/dir/y.txt' ]"
check "readdir 数量" bash -c "[ \"\$(ls -1 '$WORK/dir' | wc -l)\" -eq 1 ]"
check "unlink" bash -c "rm -f '$WORK/dir/y.txt' && [ ! -e '$WORK/dir/y.txt' ]"
check "rmdir" bash -c "rmdir '$WORK/dir' && [ ! -d '$WORK/dir' ]"

echo "[3] 截断与空文件"
: > "$WORK/empty.txt"
check "空文件" bash -c "[ \"\$(stat -c %s '$WORK/empty.txt')\" -eq 0 ]"
printf '0123456789' > "$WORK/trunc.txt"
check "truncate" bash -c "truncate -s 4 '$WORK/trunc.txt' && [ \"\$(cat '$WORK/trunc.txt')\" = '0123' ]"

echo "[4] 大文件直通（>4MB 阈值）"
head -c 6000000 /dev/urandom > "$WORK/big.bin"
check "大文件字节数" bash -c "[ \"\$(stat -c %s '$WORK/big.bin')\" -eq 6000000 ]"
check "大文件可读" bash -c "[ -n \"\$(dd if='$WORK/big.bin' bs=1M count=1 2>/dev/null | head -c 16)\" ]"

echo "[5] UTF-8 文件名"
echo utf8 > "$WORK/中文.txt"
check "中文文件名" bash -c "[ -f '$WORK/中文.txt' ] && [ \"\$(cat '$WORK/中文.txt')\" = utf8 ]"

echo "[6] 目录树遍历"
for i in $(seq 1 50); do echo "$i" > "$WORK/tree-$i.txt"; done
check "find 数量" bash -c "[ \"\$(find '$WORK' -name 'tree-*.txt' | wc -l)\" -eq 50 ]"

echo "[7] hook 命中计数"
STATS=$(DSH_SHIFT_STATS=1 stat -c %s "$WORK/a.txt" 2>&1)
echo "  info: $(echo "$STATS" | tr '\n' ' ')"
if echo "$STATS" | grep -q 'hits='; then
  pass=$((pass + 1))
  echo "  ok   hits 计数出现"
else
  fail=$((fail + 1))
  echo "  FAIL hits 计数出现"
fi

echo "[8] 符号链接（走 RPC，WSL 兼容 reparse point）"
mkdir -p "$WORK/links"
echo target-content > "$WORK/links/real.txt"
check "ln -s 创建" bash -c "ln -s real.txt '$WORK/links/l.txt' && [ -L '$WORK/links/l.txt' ]"
check "ls 报 l 类型" bash -c "[ \"\$(ls -l '$WORK/links/l.txt' | cut -c1)\" = l ]"
check "readlink 目标" bash -c "[ \"\$(readlink '$WORK/links/l.txt')\" = real.txt ]"
check "通过链接读内容" bash -c "[ \"\$(cat '$WORK/links/l.txt')\" = target-content ]"
check "find -type l" bash -c "[ \"\$(find '$WORK/links' -maxdepth 1 -type l | wc -l)\" -eq 1 ]"
check "悬空链接可读目标" bash -c "ln -s no-such-file '$WORK/links/dangling' && [ \"\$(readlink '$WORK/links/dangling')\" = no-such-file ]"
check "纯 9P 视角仍是链接" bash -c "env -u LD_PRELOAD ls -l '$WORK/links/l.txt' | cut -c1 | grep -q l"

echo "[9] inotify 桥接（远端改动 → 原生 inotify 事件）"

WATCH_DIR="$WORK/watch"
mkdir -p "$WATCH_DIR"
WATCH_SRC="$WORK/watch_test.c"
WATCH_BIN="$WORK/watch_test"
cat > "$WATCH_SRC" <<'CEOF'
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
#include <sys/inotify.h>
#include <poll.h>
int main(int argc, char **argv) {
	int fd = inotify_init1(IN_NONBLOCK);
	if (fd < 0) return 1;
	int wd = inotify_add_watch(fd, argv[1], IN_CREATE|IN_DELETE|IN_MODIFY|IN_MOVED_FROM|IN_MOVED_TO|IN_ATTRIB);
	if (wd < 0) return 2;
	int want = atoi(argv[3]);
	struct timespec t0; clock_gettime(CLOCK_MONOTONIC, &t0);
	unsigned seen = 0;
	for (;;) {
		struct timespec now; clock_gettime(CLOCK_MONOTONIC, &now);
		if (now.tv_sec - t0.tv_sec >= atoi(argv[4])) break;
		struct pollfd p = { .fd = fd, .events = POLLIN };
		if (poll(&p, 1, 100) <= 0) continue;
		char buf[8192] __attribute__((aligned(__alignof__(struct inotify_event))));
		ssize_t n = read(fd, buf, sizeof(buf));
		for (char *q = buf; q < buf + n; ) {
			struct inotify_event *ev = (struct inotify_event *)q;
			if (ev->len && strcmp(ev->name, argv[2]) == 0) {
				if (ev->mask & IN_CREATE) seen |= 1;
				if (ev->mask & (IN_MODIFY|IN_ATTRIB)) seen |= 2;
				if (ev->mask & (IN_MOVED_TO|IN_MOVED_FROM)) seen |= 4;
			}
			q += sizeof(struct inotify_event) + ev->len;
		}
		if ((seen & want) == want) { printf("OK %u\n", seen); return 0; }
	}
	printf("MISS %u\n", seen);
	return 3;
}
CEOF
if gcc -O1 -include string.h -include time.h -o "$WATCH_BIN" "$WATCH_SRC" 2>/dev/null; then
  "$WATCH_BIN" "$WATCH_DIR" target.txt 3 8 > "$WORK/watch.out" 2>&1 &
  WATCH_PID=$!
  sleep 1.5
  echo hello > "$WATCH_DIR/target.txt"
  wait $WATCH_PID 2>/dev/null
  if grep -q '^OK' "$WORK/watch.out"; then
    pass=$((pass + 1)); echo "  ok   inotify 收到 create/modify"
  else
    fail=$((fail + 1)); echo "  FAIL inotify 事件（$(cat "$WORK/watch.out" 2>/dev/null | tr '\n' ' ')）"
  fi
  # 重命名应合成 IN_MOVED_FROM/IN_MOVED_TO
  "$WATCH_BIN" "$WATCH_DIR" moved.txt 4 8 > "$WORK/watch2.out" 2>&1 &
  WATCH_PID=$!
  sleep 1.5
  echo seed > "$WATCH_DIR/old.txt"
  sleep 0.4
  mv "$WATCH_DIR/old.txt" "$WATCH_DIR/moved.txt"
  wait $WATCH_PID 2>/dev/null
  if grep -q '^OK' "$WORK/watch2.out"; then
    pass=$((pass + 1)); echo "  ok   inotify 收到重命名"
  else
    fail=$((fail + 1)); echo "  FAIL inotify 重命名（$(cat "$WORK/watch2.out" 2>/dev/null | tr '\n' ' ')）"
  fi
else
  echo "  skip gcc 不可用，跳过 inotify 检查"
fi

rm -rf "$WORK" 2>/dev/null || true
echo "----------------------------------------"
echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]