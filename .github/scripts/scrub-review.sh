#!/usr/bin/env bash
# Deletes all model output files when one of them has a credential pattern.
# publish-review.sh then posts its "did not complete" stub and fails the job.
set -euo pipefail

PATTERN='sk-ant-[A-Za-z0-9_-]{10,}|gh[pour]_[A-Za-z0-9]{20,}|ghs_[A-Za-z0-9._-]{20,}|github_pat_[A-Za-z0-9_]{20,}'
FILES=(/tmp/summary-block.md /tmp/review-comments.json /tmp/resolve-thread-ids.txt)

for f in "${FILES[@]}"; do
  if [ -f "$f" ] && grep -Eq "$PATTERN" "$f"; then
    echo "::error::Review output contains a credential pattern; discarding it."
    rm -f "${FILES[@]}"
    exit 0
  fi
done
