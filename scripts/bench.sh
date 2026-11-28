#!/usr/bin/env bash
# 基准：直连 9P vs 本插件（同一目录，多轮取中位数）。
#
# 用法：
#   bash scripts/bench.sh [目标目录] [轮数]
# 默认目标为仓库内 5k 文件的 .bench3（用 scripts/mkbench.sh 生成）。
#
# 约定（阶段二起）：
#   - ls 用 gnuls（GNU coreutils）：uutils 版 ls 的 xattr 走裸 syscall，不经过 LD_PRELOAD，
#     拿它做基准会低估插件（实测 1.1x vs 75x，纯属工具差异）。
#   - 每个用例先预热一次再计时，冷启动单独标注。
set -uo pipefail

LIB="${DSH_SHIFT_LIB:-$HOME/.dsh-wsl-shift/lib/libdshhook.so}"
TARGET="${1:-/mnt/d/contribute/dsh-wsl-shift/.bench3}"
ROUNDS="${2:-3}"

if [ ! -f "$LIB" ]; then
  echo "缺少 $LIB" >&2
  exit 1
fi
if [ ! -d "$TARGET" ]; then
  echo "目录不存在：$TARGET（先跑 scripts/mkbench.sh）" >&2
  exit 1
fi

ms() {
  local start end
  start=$(date +%s%N)
  "$@" >/dev/null 2>&1
  end=$(date +%s%N)
  echo $(( (end - start) / 1000000 ))
}

median() {
  sort -n | awk '{a[NR]=$1} END {
    if (NR==0) {print 0; exit}
    if (NR%2) print a[(NR+1)/2]; else print int((a[NR/2]+a[NR/2+1])/2)
  }'
}

run_one() { # $1=是否启用 hook(1/0) $2..=命令
  local use_hook="$1"; shift
  local times=()
  for _ in $(seq 1 "$ROUNDS"); do
    if [ "$use_hook" = "1" ]; then
      times+=("$(ms env LD_PRELOAD="$LIB" "$@")")
    else
      times+=("$(ms env -u LD_PRELOAD "$@")")
    fi
  done
  printf '%s\n' "${times[@]}" | median
}

run_pair() {
  local name="$1"; shift
  # 预热：让服务端缓存/页缓存先热起来，避免把一次性冷启动算进倍数。
  env -u LD_PRELOAD "$@" >/dev/null 2>&1
  env LD_PRELOAD="$LIB" "$@" >/dev/null 2>&1

  local direct hooked speedup
  direct=$(run_one 0 "$@")
  hooked=$(run_one 1 "$@")
  [ "$hooked" -gt 0 ] || hooked=1
  speedup=$(awk -v d="$direct" -v h="$hooked" 'BEGIN { printf "%.1f", d / h }')
  printf '| %s | %s | %s | %sx |\n' "$name" "$direct" "$hooked" "$speedup"
}

echo "目标目录：$TARGET"
echo "文件数：$(find "$TARGET" -type f -not -path '*/.git/*' 2>/dev/null | wc -l)"
echo "轮数：$ROUNDS（取中位数，已预热）"
echo
echo "| 操作 | 直连 9P (ms) | 本插件 (ms) | 加速比 |"
echo "|---|---|---|---|"

run_pair "find -printf（逐文件 stat）" find "$TARGET" -type f -printf '%s\n'
if command -v gnuls >/dev/null 2>&1; then
  run_pair "ls -lR（GNU coreutils）" gnuls -lR "$TARGET"
else
  run_pair "ls -lR（uutils，xattr 走裸 syscall）" ls -lR "$TARGET"
fi
run_pair "du -s" du -s "$TARGET"
run_pair "grep -rl（读内容）" grep -rl needle "$TARGET" --include='*.txt' 2>/dev/null
if command -v rg >/dev/null 2>&1; then
  run_pair "rg -l（Rust，绕 libc 的路径较多）" rg -l needle --glob '*.txt' "$TARGET"
fi

if [ -d "$TARGET/.git" ]; then
  ( cd "$TARGET" && run_pair "git status --porcelain" git status --porcelain )
fi

echo
echo "说明："
echo "- 收益集中在元数据密集型操作（find/du/ls -l/grep -r），阶段二实测 30~80x。"
echo "- 静态链接或直接发裸 syscall 的程序（Go 静态二进制、uutils ls 的 xattr、部分 Rust 路径）"
echo "  不经过 LD_PRELOAD，仍走 9P；这类工具请以实测为准，不要套用上表倍数。"
echo "- git status 约 8x：它把 5000 个文件的 stat 全部走一遍，剩余开销是 200+ 次 RPC 的往返。"
echo "- 大文件顺序读/写本来就是 9P 的强项（大文件直通），提升有限。"
