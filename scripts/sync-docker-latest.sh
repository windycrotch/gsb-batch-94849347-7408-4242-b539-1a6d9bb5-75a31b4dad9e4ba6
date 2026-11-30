#!/usr/bin/env bash
set -euo pipefail

image=antennarr/antennarr
api="repos/$GITHUB_REPOSITORY/releases"
version=$(gh api --paginate --slurp "$api?per_page=100" | python3 scripts/release-policy.py latest)
check_github_latest() {
  gh api "$api/latest" | jq -e --arg version "$version" \
    '.tag_name == $version and .draft == false and .prerelease == false and .immutable == true' > /dev/null
}
inspect_digest() {
  docker buildx imagetools inspect "$1" --format '{{json .Manifest}}' | jq -er .digest
}

check_github_latest
assets=$(mktemp -d)
trap 'rm -rf "$assets"' EXIT
gh release download "$version" --repo "$GITHUB_REPOSITORY" --dir "$assets" \
  --pattern IMAGE-DIGEST.txt --pattern SHA256SUMS
expected=$(awk '$2 == "IMAGE-DIGEST.txt" {print $1}' "$assets/SHA256SUMS")
actual=$(sha256sum "$assets/IMAGE-DIGEST.txt" | awk '{print $1}')
test "$actual" = "$expected"
ref=$(cat "$assets/IMAGE-DIGEST.txt")
digest=${ref#"$image@"}
[[ "$ref" == "$image@$digest" && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
test "$(inspect_digest "$image:$version")" = "$digest"

check_github_latest
docker buildx imagetools create --tag "$image:latest" "$ref"
test "$(inspect_digest "$image:latest")" = "$digest"
check_github_latest
echo "Verified $image:latest at $version ($digest)"
