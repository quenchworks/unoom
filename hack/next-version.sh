#!/usr/bin/env bash
# Prints the next release version: MAJOR.MINOR.YYYYMMDDNN, the QuenchWorks counter. NN counts releases cut on
# the same UTC day (00, 01, ...). MAJOR.MINOR change by meaning: edit BASE when the API or flags break.
set -euo pipefail
BASE=${BASE:-1.0}
today=$(date -u +%Y%m%d)
last=$(git tag -l "v${BASE}.${today}*" | sed "s/^v${BASE}.${today}//" | sort -n | tail -1)
next=0
[[ -n "$last" ]] && next=$((10#$last + 1))
printf '%s.%s%02d\n' "$BASE" "$today" "$next"
