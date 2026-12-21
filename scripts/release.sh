#!/usr/bin/env bash
# Publish a tagged snapshot on GitHub without modifying the in-app update channel.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
repo=NianDUI/PortRelay
usage() {
  echo "用法: scripts/release.sh vX.Y.Z [--no-build] [--dry-run] [--resume]"
  echo "默认从 HEAD 隔离构建。--no-build 复用 dist，--dry-run 仅预览，--resume 续传未发布的草稿。"
}
die() { echo "$*" >&2; exit 1; }
tag=${1:-}
if [[ $tag == --help || $tag == -h ]]; then usage; exit 0; fi
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { usage >&2; exit 2; }
shift
build=1 dry=0 resume=0
for arg in "$@"; do
  case "$arg" in
    --no-build) build=0 ;;
    --dry-run) dry=1 ;;
    --resume) resume=1 ;;
    *) die "未知参数 $arg" ;;
  esac
done
ref="refs/tags/$tag"
notes=''
if git show-ref --verify --quiet "$ref"; then
  [[ $(git rev-parse "$ref^{commit}") == "$(git rev-parse HEAD)" ]] || die "标签未指向当前提交"
  if [[ $(git cat-file -t "$ref") == tag ]]; then
    notes=$(git for-each-ref --format='%(contents)' "$ref" | sed '/^-----BEGIN .*SIGNATURE-----/,$d')
  fi
elif (( !dry )); then
  die "请先创建并推送标签 $tag"
fi
if (( !dry )); then
  status=$(git status --porcelain)
  [[ -z $status ]] || die "请先提交工作区变更"
  export HTTPS_PROXY="${HTTPS_PROXY:-${HTTP_PROXY:-}}"
  remote=$(gh api "repos/$repo/git/ref/tags/$tag" --jq .object.sha)
  [[ $remote == "$(git rev-parse "$ref")" ]] || die "GitHub 与本地标签不一致"
  existing=$(gh api "repos/$repo/releases?per_page=100" --paginate --jq ".[] | select(.tag_name==\"$tag\") | .draft")
  if (( resume )); then
    [[ $existing == true ]] || die "没有唯一可续传的草稿"
  else
    [[ -z $existing ]] || die "该版本已存在，仅未发布草稿可使用 --resume"
  fi
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
assets=(PortRelay-macOS-arm64.zip PortRelay-windows-amd64.zip PortRelay-android-arm64.apk
        portrelay-linux-amd64 portrelay-linux-arm64 core-darwin-arm64 core-windows-amd64.exe release.json)
if (( build )); then
  [[ -f ${PORTRELAY_KEYSTORE:-"$HOME/.android/portrelay.jks"} ]] || die "缺少 Android 正式签名密钥"
  git archive HEAD | tar -xf - -C "$work"
  (cd "$work" && PORTRELAY_SOURCE_REPO="$root" ./scripts/build-release.sh)
else
  mkdir "$work/dist"
  for f in "${assets[@]}"; do cp "dist/$f" "$work/dist/"; done
fi
# Verify the exact snapshot we will upload, including both independent versions.
go build -o "$work/check" ./cmd/release
versions=$(cd "$work" && ./check verify-github)
read -r app app_build core core_build <<< "$versions"
[[ $tag == "v$app" ]] || die "标签 $tag 与签名应用版本 v$app 不一致"
body="$work/notes.md"
{
  printf '# PortRelay %s\n\n应用 %s（构建 %s） · 独立核心 %s（构建 %s）\n\n' "$tag" "$app" "$app_build" "$core" "$core_build"
  if [[ -n $notes ]]; then printf '## 本次更新\n\n%s\n\n' "$notes"; fi
  printf '[使用指南](https://github.com/%s/blob/%s/docs/guide.md) · [节点部署](https://github.com/%s/blob/%s/docs/deployment.md)\n\n' "$repo" "$tag" "$repo" "$tag"
  cat .github/release-body.md
} > "$body"
cd "$work/dist"
shasum -a 256 "${assets[@]}" > SHA256SUMS
assets+=(SHA256SUMS)
{
  echo
  echo '```text'
  cat SHA256SUMS
  echo '```'
  printf '\n[完整提交记录](https://github.com/%s/commits/%s)\n' "$repo" "$tag"
} >> "$body"
cat "$body"
if (( dry )); then echo "预览结束，未操作 GitHub"; exit 0; fi

# Keep incomplete uploads private. Never replace an already public release.
if (( !resume )); then
  gh release create "$tag" -R "$repo" --verify-tag --draft --title "PortRelay $tag" --notes-file "$body"
fi
id=$(gh release view "$tag" -R "$repo" --json databaseId,isDraft --jq 'select(.isDraft) | .databaseId')
[[ $id =~ ^[0-9]+$ ]] || die "未找到可续传的草稿，已公开的版本不会被覆盖"
inventory() {
  gh api "repos/$repo/releases/$id/assets?per_page=100" --jq '.[] | select(.state=="uploaded") | [.name,.digest] | @tsv' | LC_ALL=C sort
}
inventory > "$work/remote"
pending=()
for f in "${assets[@]}"; do
  hash=$(shasum -a 256 "$f" | awk '{print $1}')
  printf '%s\tsha256:%s\n' "$f" "$hash" >> "$work/local"
  if grep -Fxq "$f"$'\t'"sha256:$hash" "$work/remote"; then continue; fi
  echo "上传 $f"
  pending+=("$f")
done
if (( ${#pending[@]} )); then
  gh release upload "$tag" "${pending[@]}" -R "$repo" --clobber
fi
LC_ALL=C sort "$work/local" > "$work/expected"
inventory > "$work/remote"
diff -u "$work/expected" "$work/remote" || die "远端文件或摘要不一致，保留草稿"
gh release edit "$tag" -R "$repo" --notes-file "$body" --draft=false --latest
echo "https://github.com/$repo/releases/tag/$tag"

# Install only from the freshly published snapshot, even for isolated builds.
if [[ $(uname -sm) == "Darwin arm64" && ${PORTRELAY_SKIP_MAC_INSTALL:-0} != 1 ]]; then
  python3 "$root/scripts/update-local-mac.py" --dist "$work/dist" ||
    die "GitHub 已发布，本机更新失败。请检查应用目录，不要重复发版。"
fi
