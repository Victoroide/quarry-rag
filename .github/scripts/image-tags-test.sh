#!/usr/bin/env bash
# Pushes a small image by digest to a registry on this machine and adds its tags
# with the script of the release. Nothing leaves the machine. Needs Docker with
# host networking.
set -euo pipefail

scripts=$(cd "$(dirname "$0")" && pwd)
scratch=$(mktemp -d)
name="image-tags-test-$$"
cleanup() {
  docker rm -f "$name" > /dev/null 2>&1 || true
  docker buildx rm "$name" > /dev/null 2>&1 || true
  rm -rf "$scratch"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

port=${REGISTRY_PORT:-5000}
docker run -d --name "$name" --network host -e "REGISTRY_HTTP_ADDR=127.0.0.1:$port" \
  registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373 > /dev/null
docker buildx create --name "$name" --driver docker-container --driver-opt network=host > /dev/null
image="localhost:$port/owner/project"

mkdir "$scratch/bin"
printf '#!/bin/sh\necho '\''[[{"tag_name":"v1.2.2","draft":false,"prerelease":false}]]'\''\n' > "$scratch/bin/gh"
chmod +x "$scratch/bin/gh"
export PATH="$scratch/bin:$PATH"

push() {
  mkdir "$scratch/$1"
  echo "$1" > "$scratch/$1/content"
  printf 'FROM scratch\nCOPY content /\n' > "$scratch/$1/Dockerfile"
  docker buildx build --builder "$name" --quiet --platform linux/amd64,linux/arm64 --provenance=mode=max \
    --output "type=image,name=$image,push-by-digest=true,name-canonical=true,push=true" \
    --metadata-file "$scratch/$1.json" "$scratch/$1" > /dev/null
  jq -er '."containerimage.digest"' "$scratch/$1.json"
}

first=$(push first)
second=$(push second)
[[ $first != "$second" ]] || fail 'the two images are the same'
docker buildx imagetools inspect --raw "$image@$first" > "$scratch/index"
grep -Fq attestation-manifest "$scratch/index" || fail 'the image has no provenance'
[[ -z $("$scripts/image-tags.sh" find "$image" v1.2.3) ]] || fail 'the push by digest made a tag'
echo 'PASS: an image pushed by digest has no tag'

for _ in 1 2; do
  "$scripts/image-tags.sh" add "$image" v1.2.3 "$first" owner/project
done
for tag in 1.2.3 v1.2.3 1.2 latest; do
  docker buildx imagetools inspect --raw "$image:$tag" | cmp - "$scratch/index" || fail "$tag is another image"
done
[[ $("$scripts/image-tags.sh" find "$image" v1.2.3) == "$first" ]] || fail 'the version has another digest'
echo 'PASS: every tag names the unchanged image'

if "$scripts/image-tags.sh" add "$image" v1.2.3 "$second" owner/project 2> "$scratch/errors"; then
  fail 'a public version was replaced'
fi
grep -Fq 'is not replaced' "$scratch/errors" || fail "wrong refusal: $(cat "$scratch/errors")"
[[ $("$scripts/image-tags.sh" find "$image" v1.2.3) == "$first" ]] || fail 'the refusal changed a tag'
echo 'PASS: a public version keeps its image'

docker stop "$name" > /dev/null
if "$scripts/image-tags.sh" find "$image" v1.2.3 2> /dev/null; then
  fail 'an unreachable registry counts as a missing tag'
fi
echo 'PASS: an unreachable registry is an error'
