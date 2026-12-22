#!/usr/bin/env bash
# Prints true if the tag is the newest stable version among the published
# releases, and false otherwise. It does not compare with tags, because the tag
# of a refused release stays.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo 'usage: newest-version.sh <owner/repository> <tag>' >&2
  exit 1
fi

newest=$(gh api --paginate --slurp "repos/$1/releases?per_page=100" | jq -r --arg tag "$2" '
  [.[][] | select((.draft or .prerelease) | not) | .tag_name] + [$tag]
  | map(select(test("^v[0-9]+[.][0-9]+[.][0-9]+$")))
  | max_by(ltrimstr("v") | split(".") | map(tonumber)) == $tag')
if [[ $newest != true && $newest != false ]]; then
  echo 'cannot read the published releases' >&2
  exit 1
fi
echo "$newest"
