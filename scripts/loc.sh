#!/usr/bin/env bash
# 計算所有非測試 .go 檔的行數及總和 (不含 examples/)。
# 用法: ./loc.sh [目錄]   (預設為目前目錄)
set -euo pipefail

root="${1:-.}"

find "$root" \
  -type d \( -name vendor -o -name .git -o -name testdata -o -name examples \) -prune -o \
  -type f -name '*.go' ! -name '*_test.go' -print0 |
  sort -z |
  xargs -0 wc -l |
  awk '
    $2 == "total" && NF == 2 { next }  # 忽略 wc 自帶的 total (檔案多時可能出現多次)
    {
      cnt = $1; file = $0
      sub(/^[ \t]*[0-9]+[ \t]+/, "", file)  # 保留含空白的檔名
      printf "%8d  %s\n", cnt, file; sum += cnt; n++
    }
    END { printf "%8d  TOTAL (%d files)\n", sum, n }
  '
