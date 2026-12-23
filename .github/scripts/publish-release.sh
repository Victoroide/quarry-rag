#!/usr/bin/env bash
# Publishes the release of a tag with every file of a directory. The files go to
# a draft, which only people with write access see, and the draft is published
# when it holds all of them. A repeated run finishes the draft. A release that is
# already public is not changed.
set -euo pipefail
export LC_ALL=C

fail() {
  echo "$*" >&2
  exit 1
}

if [[ $# -ne 3 ]]; then
  fail 'usage: publish-release.sh <owner/repository> <tag> <directory>'
fi
repository=$1
tag=$2
directory=$3
attempts=12
poll_seconds=${RELEASE_POLL_SECONDS:-5}
scripts=$(cd "$(dirname "$0")" && pwd)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

shopt -s nullglob
files=("$directory"/*)
[[ ${#files[@]} -gt 0 ]] || fail "no files in $directory"
"$scripts/release-notes.sh" "$tag" > "$stage/notes.md"
prerelease=false
if [[ $tag == *-* ]]; then
  prerelease=true
fi

read_releases() {
  gh api --paginate --slurp "repos/$repository/releases?per_page=100" |
    jq -e --arg tag "$tag" '[.[][] | select(.tag_name == $tag)]' > "$stage/releases.json"
}

# assets <filter> prints the name, digest and state of each file of a release.
assets() {
  jq -r "$1"' | .assets[] | [.name, .digest, .state] | @tsv' "$stage/releases.json" | sort
}

for file in "${files[@]}"; do
  if command -v sha256sum > /dev/null 2>&1; then
    sum=$(sha256sum < "$file")
  else
    sum=$(shasum -a 256 < "$file")
  fi
  printf '%s\tsha256:%s\tuploaded\n' "${file##*/}" "${sum%% *}"
done | sort > "$stage/wanted"

read_releases
if jq -e 'any(.[]; .draft | not)' "$stage/releases.json" > /dev/null; then
  # A repeated build signs the files again, so only the names are compared.
  assets '.[] | select(.draft | not)' | cut -f1,3 > "$stage/found"
  cut -f1,3 "$stage/wanted" | diff -u - "$stage/found" >&2 ||
    fail "the public release $tag has other files than this build and is not changed"
  echo "The release $tag is already public."
  exit 0
fi

drafts=$(jq length "$stage/releases.json")
[[ $drafts -le 1 ]] || fail "$tag has $drafts drafts: delete all but one"
if [[ $drafts -eq 0 ]]; then
  # One command creates and fills the draft, because a new draft cannot be found by its tag at once.
  gh release create "$tag" "${files[@]}" --repo "$repository" --draft --verify-tag --title "$tag" --notes-file "$stage/notes.md"
else
  gh release upload "$tag" "${files[@]}" --repo "$repository" --clobber
fi

# The list of releases can be some seconds late.
until
  read_releases
  assets '.[] | select(.draft)' > "$stage/found"
  diff -u "$stage/wanted" "$stage/found" > "$stage/difference"
do
  attempts=$((attempts - 1))
  if [[ $attempts -eq 0 ]]; then
    cat "$stage/difference" >&2
    fail "the draft of $tag does not hold exactly the files of this build: delete the draft and run the job again"
  fi
  sleep "$poll_seconds"
done
latest=$("$scripts/newest-version.sh" "$repository" "$tag")
gh release edit "$tag" --repo "$repository" --tag "$tag" --verify-tag --title "$tag" --notes-file "$stage/notes.md" \
  --prerelease="$prerelease" --latest="$latest" --draft=false
