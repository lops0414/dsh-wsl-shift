#!/usr/bin/env bash
# 验证 hook 是否真的在拦截：优先用 strace（若安装），否则用内置计数与耗时对比。
#
# 用法：bash scripts/verify-hook.sh [探测路径]
set -uo pipefail

LIB="$HOME/.dsh-wsl-shift/lib/libdshhook.so"
if [ ! -f "$LIB" ]; then
  echo "缺少 $LIB；先运行 scripts/build.ps1 并把 .so 装进 WSL" >&2
  exit 1
fi
PROBE="${1:-/mnt/d/contribute/dsh-wsl-shift}"
if [ ! -e "$PROBE" ]; then
  echo "探测路径不存在：$PROBE" >&2
  exit 1
fi

ok=0
bad=0

echo "== 1. 内置计数（应出现 hits=）=="
STATS=$(LD_PRELOAD="$LIB" DSH_SHIFT_STATS=1 stat -c '%F' "$PROBE" 2>&1 1>/dev/null)
echo "  $STATS"
if echo "$STATS" | grep -q 'hits=[1-9]'; then
  ok=$((ok + 1)); echo "  ok   hook 命中"
else
  bad=$((bad + 1)); echo "  FAIL hook 未命中（检查 DSH_SHIFT_ENDPOINT/TOKEN 与 Server 是否在跑）"
fi

echo "== 2. 耗时对比（stat-heavy 遍历）=="
DIR=$(dirname "$PROBE")
DIRECT_MS=0
HOOKED_MS=0
start=$(date +%s%N)
env -u LD_PRELOAD find "$DIR" -maxdepth 1 -type f -printf '%s\n' >/dev/null 2>&1
end=$(date +%s%N)
DIRECT_MS=$(( (end - start) / 1000000 ))
start=$(date +%s%N)
LD_PRELOAD="$LIB" find "$DIR" -maxdepth 1 -type f -printf '%s\n' >/dev/null 2>&1
end=$(date +%s%N)
HOOKED_MS=$(( (end - start) / 1000000 ))
echo "  direct=${DIRECT_MS}ms hooked=${HOOKED_MS}ms"
if [ "$HOOKED_MS" -le "$DIRECT_MS" ]; then
  ok=$((ok + 1)); echo "  ok   不慢于直连"
else
  bad=$((bad + 1)); echo "  WARN hook 更慢（小目录/冷缓存时正常，见 docs/benchmark.md）"
fi

echo "== 3. strace 证据（可选）=="
if command -v strace >/dev/null 2>&1; then
  echo "  采集中（openat/statx/close）..."
  LD_PRELOAD="$LIB" strace -f -e trace=openat,statx,close -o /tmp/dsh-shift-strace.txt stat -c '%s' "$PROBE" >/dev/null 2>&1 || true
  if grep -q 'memfd' /tmp/dsh-shift-strace.txt 2>/dev/null; then
    ok=$((ok + 1)); echo "  ok   能看到 memfd 痕迹"
  else
    echo "  info 未见 memfd 痕迹（stat 不一定触发 open，属正常）"
  fi
  echo "  完整记录：/tmp/dsh-shift-strace.txt"
else
  echo "  skip 未安装 strace（用上面的计数与耗时作为证据）"
fi

echo "----------------------------------------"
echo "ok=$ok bad=$bad"
[ "$bad" -eq 0 ]