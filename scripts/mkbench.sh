#!/usr/bin/env bash
# 生成基准仓库：50 目录 × 100 文件 = 5000 个小文件，并做一个初始 commit。
# 用法：bash scripts/mkbench.sh [目标目录]
set -euo pipefail

ROOT="${1:-/mnt/d/contribute/dsh-wsl-shift/.bench3}"

rm -rf "$ROOT"
mkdir -p "$ROOT"
cd "$ROOT"
for d in $(seq 1 50); do
  mkdir -p "d$d"
  for f in $(seq 1 100); do
    printf 'needle %s %s\n' "$d" "$f" > "d$d/f$f.txt"
  done
done
git init -q .
git add -A
git -c user.email=bench@local -c user.name=bench commit -qm initial

echo "仓库：$ROOT"
echo "文件：$(find . -type f -not -path './.git/*' | wc -l)"
