#!/usr/bin/env bash
# 基准：直连 9P vs 本插件（在同一个目录上对比）。
#
# 用法：
#   bash scripts/bench.sh [目标目录]
# 默认目标为 5k 文件仓库；也可以指向 /mnt/c/Windows/System32 这类大目录。
set -uo pipefail

LIB="$HOME/.dsh-wsl-shift/lib/libdshhook.so"
TARGET="${1:-/mnt/d/contribute/dsh-wsl-shift}"

if [ ! -f "$LIB" ]; then
  echo "缺少 $LIB" >&2
  exit 1
fi
if [ ! -d "$TARGET" ]; then
  echo "目录不存在：$TARGET" >&2
  exit 1
fi

ms() {
  local start end
  start=$(date +%s%N)
  "$@" >/dev/null 2>&1
  end=$(date +%s%N)
  echo $(( (end - start) / 1000000 ))
}

run_pair() {
  local name="$1"
  shift
  local direct hooked speedup
  direct=$(ms env -u LD_PRELOAD "$@")
  # 预热一次，避免把冷缓存算进去。
  LD_PRELOAD="$LIB" "$@" >/dev/null 2>&1
  hooked=$(ms env LD_PRELOAD="$LIB" "$@")
  if [ "$hooked" -gt 0 ]; then
    speedup=$(awk -v d="$direct" -v h="$hooked" 'BEGIN { printf "%.1f", d / h }')
  else
    speedup="inf"
  fi
  printf '| %s | %s ms | %s ms | %sx |\n' "$name" "$direct" "$hooked" "$speedup"
}

echo "目标目录：$TARGET"
echo "文件数：$(find "$TARGET" -type f 2>/dev/null | wc -l)"
echo
echo "| 操作 | 直连 9P | 本插件 | 加速比 |"
echo "|---|---|---|---|"

run_pair "find -printf（逐文件 stat）" find "$TARGET" -type f -printf '%s\n'
run_pair "ls -lR" ls -lR "$TARGET"
run_pair "du -s" du -s "$TARGET"
run_pair "grep -r（读内容）" grep -r "dsh-wsl-shift" "$TARGET" --include=*.md

if [ -d "$TARGET/.git" ]; then
  ( cd "$TARGET" && run_pair "git status --porcelain" git status --porcelain )
fi

echo
echo "说明："
echo "- 收益集中在元数据密集型操作；大文件顺序读/写本来就是 9P 的强项，提升有限。"
echo "- 静态链接的二进制（Go 工具链等）不经过 LD_PRELOAD，仍走 9P。"
echo "- 结果会随目录规模、缓存命中率、并发情况波动，请以多轮中位数为准。"