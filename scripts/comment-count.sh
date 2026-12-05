#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

count_slash() {
  xargs -r awk '
    BEGIN { n = 0 }
    { line = $0; sub(/^[ \t]*/, "", line) }
    inblock {
      n++
      if (index(line, "*/")) inblock = 0
      next
    }
    line ~ /^\/\// { n++; next }
    line ~ /^\{?\/\*/ {
      n++
      if (!index(substr(line, 3), "*/")) inblock = 1
      next
    }
    END { print n }
  '
}

count_hash() {
  xargs -r awk '
    BEGIN { n = 0 }
    FNR == 1 && /^#!/ { next }
    { line = $0; sub(/^[ \t]*/, "", line) }
    line ~ /^#/ { n++ }
    END { print n }
  '
}

count_tla() {
  xargs -r awk '
    BEGIN { n = 0 }
    { line = $0; sub(/^[ \t]*/, "", line) }
    inblock {
      n++
      if (index(line, "*)")) inblock = 0
      next
    }
    line ~ /^\\\*/ { n++; next }
    line ~ /^\(\*/ {
      n++
      if (!index(line, "*)")) inblock = 1
      next
    }
    END { print n }
  '
}

files() {
  git ls-files "$@" \
    | grep -v '^sdk/typescript/src/generated/' \
    | grep -v '^api/openapi.yaml$' \
    | grep -v '^internal/db/migrations/0001_' \
    | grep -v '^internal/db/migrations/0002_'
}

printf 'go    %s\n' "$(files '*.go' | count_slash)"
printf 'ts    %s\n' "$(files '*.ts' | count_slash)"
printf 'tsx   %s\n' "$(files '*.tsx' | count_slash)"
printf 'css   %s\n' "$(files '*.css' | count_slash)"
printf 'sh    %s\n' "$(files '*.sh' | count_hash)"
printf 'yaml  %s\n' "$(files '*.yml' '*.yaml' | count_hash)"
printf 'tla   %s\n' "$(files '*.tla' '*.cfg' | count_tla)"
