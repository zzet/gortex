#!/usr/bin/env bash
# Run from the fork's protected publishing context. Never replace published
# assets or move tags. The Actions token keeps upstream release jobs dormant.
set -euo pipefail
repo=rcarmo/gortex
tag=${1:?expected a prerelease tag}
run=${2:?expected a build run ID}
[[ "$tag" =~ ^rcarmo-v[0-9]+\.[0-9]+\.[0-9]+-pre\.[0-9]+$ ]]
[[ "$run" =~ ^[0-9]+$ ]]
sha=$(gh api "repos/$repo/commits/$tag" --jq '.sha')
comparison=$(gh api "repos/$repo/compare/$sha...main" --jq '.status')
[[ "$comparison" == ahead || "$comparison" == identical ]]
gh api "repos/$repo/actions/runs/$run" | jq -e --arg sha "$sha" --arg tag "$tag" '
  .path == ".github/workflows/fork-linux.yml" and .event == "push" and
  .conclusion == "success" and .head_branch == $tag and .head_sha == $sha
' >/dev/null
pin=$(gh api "repos/$repo/contents/gortex-web.ref?ref=$sha" --jq '.content' | base64 -d)
[[ "$pin" =~ ^[0-9a-f]{40}$ ]]

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
cd "$scratch"
gh run download "$run" -R "$repo" --pattern 'gortex-linux-*'
for arch in amd64 arm64; do
  archive="gortex_linux_$arch.tar.gz"
  folder="gortex-linux-$arch"
  (cd "$folder" && sha256sum "$archive" | cmp - "$archive.sha256")
  tar -xOf "$folder/$archive" ./BUILD-REVISIONS | cmp - <(printf 'gortex %s\ngortex-web %s\n' "$sha" "$pin")
  mv "$folder/$archive" ./
done
sha256sum gortex_linux_{amd64,arm64}.tar.gz > SHA256SUMS

if ! release=$(gh release view "$tag" -R "$repo" --json databaseId,isDraft,isPrerelease); then
  cat > notes.md <<NOTES
Linux AMD64 and ARM64 archives contain a statically linked executable with the embedded web UI. Verify the archive with \`sha256sum --ignore-missing -c SHA256SUMS\`, extract it, then run:

\`\`\`sh
./gortex daemon start --http-addr 127.0.0.1:7411
\`\`\`

Open <http://127.0.0.1:7411/>. Node.js is unnecessary at runtime. See the [CI build and smoke tests](https://github.com/$repo/actions/runs/$run). The archives record both source commits and include the separate web licence.

Built with Gortex by [Andrey Kumanyaev](https://github.com/zzet/gortex).
NOTES
  gh release create "$tag" -R "$repo" --verify-tag --draft --prerelease --title "$tag" --notes-file notes.md
  release=$(gh release view "$tag" -R "$repo" --json databaseId,isDraft,isPrerelease)
fi
jq -e '.isDraft and .isPrerelease' <<<"$release" >/dev/null
id=$(jq -er '.databaseId' <<<"$release")
assets="repos/$repo/releases/$id/assets"
for asset in gortex_linux_{amd64,arm64}.tar.gz SHA256SUMS; do
  sum=$(sha256sum "$asset" | cut -d' ' -f1)
  remote=$(gh api "$assets" --jq ".[] | select(.name == \"$asset\") | .digest // \"missing digest\"")
  if [[ -z "$remote" ]]; then
    gh release upload "$tag" "$asset" -R "$repo"
  fi
  remote=$(gh api "$assets" --jq ".[] | select(.name == \"$asset\") | .digest")
  test "$remote" = "sha256:$sum"
done
gh release edit "$tag" -R "$repo" --draft=false --prerelease --latest=false
