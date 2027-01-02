#!/usr/bin/env bash
# Run a cluster workflow on this branch's pushed commit, wait for it, and print
# what it checked. Usage: run.sh [workflow file], default e2e.yml.
set -euo pipefail
workflow=${1:-e2e.yml}
branch=$(git symbolic-ref --short HEAD)
commit=$(git rev-parse HEAD)

# The runner tests what is on GitHub, so stop if that isn't the local code.
if [ -n "$(git status --porcelain)" ]; then
  echo "Uncommitted changes would not be tested. Commit them first." >&2
  exit 2
fi
if [ "$(git ls-remote origin "refs/heads/$branch" | cut -f1)" != "$commit" ]; then
  echo "origin/$branch is not at ${commit:0:7}. Push it first." >&2
  exit 2
fi

newest() {
  gh run list --workflow "$workflow" --commit "$commit" --event workflow_dispatch \
    --limit 1 --json databaseId --jq '.[0].databaseId // 0'
}
before=$(newest)
gh workflow run "$workflow" --ref "$branch"
id=$before
for _ in $(seq 30); do
  sleep 2
  id=$(newest)
  [ "$id" = "$before" ] || break
done
if [ "$id" = "$before" ]; then
  echo "GitHub did not start the run within a minute." >&2
  exit 1
fi

status=0
gh run watch "$id" --exit-status --interval 15 >/dev/null || status=$?
gh run view "$id" --json url,headSha,conclusion --jq '"\(.conclusion)  \(.headSha[:7])  \(.url)"'
log=$(mktemp)
# gh prints an escape character as a literal "^[".
gh run view "$id" --log | cut -f3- |
  LC_ALL=C sed -E 's/^[^ ]*Z //; s/\^\[\[[0-9;]*m//g' >"$log" || true
if [ "$status" -eq 0 ]; then
  grep -E '^Manager |STEP:|^• |^Ran |^SUCCESS|condition met|successfully rolled out' "$log" || true
else
  # A failure also logs the objects, the controller log and every metric, which
  # is too much to print.
  grep -E '\[(FAILED|FAIL|TIMEDOUT|PANICKED)\]|^Ran |^FAIL!|##\[error\]' "$log" || echo "No failed spec in the log."
  echo "Full log: $log"
fi
exit "$status"
