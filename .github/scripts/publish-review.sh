#!/usr/bin/env bash
# Publishes the review that the model wrote to /tmp/summary-block.md (required)
# and /tmp/review-comments.json (optional). A missing summary posts a stub and
# fails the job. Rejected comments go to the job summary, and the job fails.
# Required env: GH_TOKEN, GH_REPO (owner/repo), PR_NUMBER, PR_HEAD_SHA.
set -euo pipefail

: "${GH_REPO:?}" "${PR_NUMBER:?}" "${PR_HEAD_SHA:?}"

MARKER="<!-- claude-code-review:summary -->"
END_MARKER="<!-- /claude-code-review:summary -->"
SUMMARY=/tmp/summary-block.md
COMMENTS=/tmp/review-comments.json
STATUS=0

if [ ! -s "$SUMMARY" ]; then
  RUN_URL="${GITHUB_SERVER_URL:-https://github.com}/${GH_REPO}/actions/runs/${GITHUB_RUN_ID:-}"
  {
    echo "> [!WARNING]"
    echo ">"
    echo "> **Review did not complete**"
    echo ">"
    echo "> The automated review produced no summary. See the [run](${RUN_URL})."
  } > "$SUMMARY"
  STATUS=1
fi

{
  echo "$MARKER"
  echo
  cat "$SUMMARY"
  echo
  echo "$END_MARKER"
} > /tmp/summary-marked.md

gh api "repos/${GH_REPO}/pulls/${PR_NUMBER}" --jq '.body // ""' > /tmp/pr-body.md

STICKY_MARKER="$MARKER" END_MARKER="$END_MARKER" python3 - <<'PY'
import os, re, pathlib
marker = os.environ["STICKY_MARKER"]
end    = os.environ["END_MARKER"]
body   = pathlib.Path("/tmp/pr-body.md").read_text()
block  = pathlib.Path("/tmp/summary-marked.md").read_text().rstrip() + "\n"
pattern = re.compile(re.escape(marker) + r".*?" + re.escape(end) + r"\s*", re.DOTALL)
body = pattern.sub("", body).rstrip()
new  = (body + "\n\n" + block) if body else block
pathlib.Path("/tmp/pr-body.new.md").write_text(new)
PY

gh api --method PATCH "repos/${GH_REPO}/pulls/${PR_NUMBER}" --field body=@/tmp/pr-body.new.md > /dev/null
echo "Sticky summary upserted into PR #${PR_NUMBER}."

if [ -s "$COMMENTS" ] && ! jq -e '. == []' "$COMMENTS" > /dev/null 2>&1; then
  if jq -n --arg sha "$PR_HEAD_SHA" --slurpfile c "$COMMENTS" \
      '{commit_id:$sha, event:"COMMENT", comments:$c[0]}' > /tmp/review.json &&
    gh api -X POST "repos/${GH_REPO}/pulls/${PR_NUMBER}/reviews" --input /tmp/review.json > /dev/null; then
    echo "Posted $(jq 'length' "$COMMENTS") inline comment(s)."
  else
    {
      echo "Inline comments that GitHub did not accept:"
      echo
      echo "~~~~json"
      cat "$COMMENTS"
      echo
      echo "~~~~"
    } >> "$GITHUB_STEP_SUMMARY"
    echo "::error::The inline comments were not posted. The job summary has them."
    STATUS=1
  fi
fi

exit "$STATUS"
