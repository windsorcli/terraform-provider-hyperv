#!/usr/bin/env bash
# Writes the PR's unresolved bot threads to pr-review/threads.json, with only
# the first comment of each. Sets the step output `count` to the number of
# threads with no human reply.
# Required env: GH_TOKEN, GH_REPO (owner/repo), PR_NUMBER.
set -euo pipefail

: "${GH_REPO:?}" "${PR_NUMBER:?}"

OUT=pr-review/threads.json

mkdir -p pr-review
# shellcheck disable=SC2016  # $owner/$repo/$num are GraphQL variables, passed via -F
gh api graphql -f query='
  query($owner:String!,$repo:String!,$num:Int!){
    repository(owner:$owner,name:$repo){
      pullRequest(number:$num){
        reviewThreads(first:100){ nodes{ id isResolved isOutdated
          comments(first:100){ nodes{ author{ __typename login } path line body } } } } } } }' \
  -F owner="${GH_REPO%/*}" -F repo="${GH_REPO#*/}" -F num="$PR_NUMBER" \
  --jq 'def bot: .author.__typename == "Bot" and (.author.login | test("^(github-actions|claude)$"));
        [.data.repository.pullRequest.reviewThreads.nodes[]
         | select(.isResolved == false)
         | select(.comments.nodes[0] | bot)
         | {id, isOutdated, hasHumanReply: (all(.comments.nodes[]; bot) | not)}
           + (.comments.nodes[0] | {path, line, body})]' > "$OUT"

COUNT="$(jq '[.[] | select(.hasHumanReply | not)] | length' "$OUT")"
echo "count=$COUNT" >> "$GITHUB_OUTPUT"
echo "Unresolved bot threads with no human reply: $COUNT"
