#!/usr/bin/env bash
# Refuses a release unless the tagged commit is on main, or on the release
# branch of its minor version, and every check that main requires succeeded.
# Checks that have not finished are waited for. Any API error is a refusal.
#
# PULL_REQUEST_CHECKS names, one on each line, the checks that run only on pull
# requests. They are read from the pull request that was merged as the commit.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo 'usage: check-tagged-commit.sh <owner/repository> <tag> <commit>' >&2
  exit 1
fi
repository=$1
tag=$2
commit=$3
wait_seconds=${RELEASE_WAIT_SECONDS:-2700}
poll_seconds=${RELEASE_POLL_SECONDS:-60}

refuse() {
  echo "release refused: $*" >&2
  exit 1
}

[[ $tag =~ ^v([0-9]+\.[0-9]+)\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || refuse "tag $tag is not a version"
release_branch="release/${BASH_REMATCH[1]}"
[[ $commit =~ ^[0-9a-f]{40}$ ]] || refuse "$commit is not a commit"

# list <path> prints every page of a list as one array of pages.
list() {
  gh api --paginate --slurp "repos/$repository/$1"
}

# branch_contains <branch> <message for a branch that cannot be read>
branch_contains() {
  local status
  # The full name keeps a tag from standing in for the branch.
  status=$(gh api "repos/$repository/compare/refs/heads/$1...$commit?per_page=1" | jq -er .status) ||
    refuse "$2"
  case $status in
    identical | behind) return 0 ;;
    ahead | diverged) return 1 ;;
    *) refuse "$commit compares with $1 as $status" ;;
  esac
}

# check_runs <commit> prints the latest run of each check in each check suite.
check_runs() {
  list "commits/$1/check-runs?filter=latest&per_page=100" |
    jq -ec '[.[].check_runs[] | {name, status, conclusion, app: .app.id}]'
}

if branch_contains main "cannot read whether $commit is on main"; then
  branch=main
elif branch_contains "$release_branch" \
  "$commit is not on main, and $release_branch does not exist or cannot be read"; then
  branch=$release_branch
else
  refuse "$commit is neither on main nor on $release_branch"
fi
echo "$commit is on $branch"

required=$(list 'rules/branches/main?per_page=100' | jq -ec '
  [.[][] | select(.type == "required_status_checks") | .parameters.required_status_checks[]]
  | unique | select(length > 0)') ||
  refuse 'cannot read the checks that main requires'

deadline=$((SECONDS + wait_seconds))
while true; do
  commit_runs=$(check_runs "$commit") || refuse "cannot read the checks of $commit"
  head=$(list "commits/$commit/pulls?per_page=100" | jq -er --arg commit "$commit" --arg branch "$branch" '
    [.[][] | select(.merged_at != null and .merge_commit_sha == $commit and .base.ref == $branch) | .head.sha]
    | first // "none"') || refuse "cannot read the pull request of $commit"
  head_runs='[]'
  if [[ $head != none ]]; then
    head_runs=$(check_runs "$head") || refuse "cannot read the checks of $head"
  fi

  results=$(jq -enr --argjson required "$required" --argjson commit_runs "$commit_runs" \
    --argjson head_runs "$head_runs" --arg pull_request_checks "${PULL_REQUEST_CHECKS:-}" '
    ($pull_request_checks | split("\n")) as $from_head
    | $required[] | . as $check
    | (if $from_head | index($check.context) then $head_runs else $commit_runs end)
    | map(select(.name == $check.context
        and ($check.integration_id == null or .app == $check.integration_id)))
    | map(if .status != "completed" then "running" else .conclusion // "no result" end) as $all
    | ($all - ["success", "running"]) as $bad
    | (if $all == [] then "missing"
       elif $bad != [] then $bad[0]
       elif $all | index("running") then "running"
       else "success" end) as $result
    | "\($check.context): \($result)"') || refuse "cannot read the checks of $commit"

  pending=$(grep -E ': (missing|running)$' <<< "$results" || true)
  unsuccessful=$(grep -Ev ': (success|missing|running)$' <<< "$results" || true)
  if [[ -n $unsuccessful ]]; then
    refuse "required checks did not succeed"$'\n'"$unsuccessful"
  fi
  if [[ -z $pending ]]; then
    echo "$results"
    exit 0
  fi
  if ((SECONDS >= deadline)); then
    refuse "required checks have not finished"$'\n'"$pending"
  fi
  echo "waiting for:"$'\n'"$pending"
  sleep "$poll_seconds"
done
