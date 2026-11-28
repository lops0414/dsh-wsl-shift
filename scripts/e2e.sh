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

rm -rf "$WORK"
echo "----------------------------------------"
echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]