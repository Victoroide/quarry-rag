#!/usr/bin/env bash
# find prints the digest that the version tags of an image have, or nothing if
# the version has no tag yet. add gives a pushed digest its tags without a new
# build. A version tag never changes its digest. X.Y and latest move only to
# the newest version. Any answer other than a digest or "not found" is an error.
set -euo pipefail

fail() {
  echo "$*" >&2
  exit 1
}

if [[ ! ($# -eq 3 && $1 == find) && ! ($# -eq 5 && $1 == add) ]]; then
  fail 'usage: image-tags.sh find <image> <tag> or image-tags.sh add <image> <tag> <digest> <owner/repository>'
fi
mode=$1
image=$2
tag=$3
[[ $tag =~ ^v([0-9]+\.[0-9]+)\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || fail "tag $tag is not a version"
minor=${BASH_REMATCH[1]}
version_tags=("${tag#v}" "$tag")
scripts=$(cd "$(dirname "$0")" && pwd)
errors=$(mktemp)
trap 'rm -f "$errors"' EXIT

digest_of() {
  local answer
  if answer=$(docker buildx imagetools inspect --format '{{.Manifest.Digest}}' "$1" 2> "$errors"); then
    [[ $answer =~ ^sha256:[0-9a-f]{64}$ ]] || fail "$1 has no valid digest: $answer"
    echo "$answer"
  elif ! grep -Fxq "ERROR: $1: not found" "$errors"; then
    cat "$errors" >&2
    fail "cannot read $1"
  fi
}

public=''
for name in "${version_tags[@]}"; do
  current=$(digest_of "$image:$name")
  if [[ -n $public && -n $current && $current != "$public" ]]; then
    fail "the tags of $tag have different digests: $public and $current"
  fi
  public=${current:-$public}
done
if [[ $mode == find ]]; then
  echo "$public"
  exit 0
fi

digest=$4
repository=$5
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || fail "invalid digest: $digest"
if [[ -n $public && $public != "$digest" ]]; then
  fail "$tag is public with $public and is not replaced with $digest"
fi
names=("${version_tags[@]}")
newest_minor=$("$scripts/newest-version.sh" "$repository" "$tag" minor)
newest=$("$scripts/newest-version.sh" "$repository" "$tag")
if [[ $newest_minor == true ]]; then
  names+=("$minor")
fi
if [[ $newest == true ]]; then
  names+=(latest)
fi

for name in "${names[@]}"; do
  current=$(digest_of "$image:$name")
  if [[ $current != "$digest" ]]; then
    docker buildx imagetools create --tag "$image:$name" "$image@$digest"
    current=$(digest_of "$image:$name")
    [[ $current == "$digest" ]] || fail "$image:$name has the digest ${current:-none} instead of $digest"
  fi
  echo "$image:$name is $digest"
done
