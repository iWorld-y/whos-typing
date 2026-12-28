#!/usr/bin/env bash
# 在本机打包并校验已推送的 master，核对 GitHub 草稿中的 DMG 后发布。
set -euo pipefail

project_dir=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
cd "$project_dir"

commit=$(git rev-parse HEAD)
check_master() {
	if [[ -n "$(git status --porcelain=v1 --untracked-files=all)" ]]; then
		printf '%s\n' '工作区有未提交改动，请先提交或处理后再发布。' >&2
		exit 1
	fi
	if [[ "$(git branch --show-current)" != master ]]; then
		printf '%s\n' '请在 master 分支执行发布。' >&2
		exit 1
	fi
	git fetch --no-tags origin master
	if [[ "$(git rev-parse HEAD)" != "$commit" || "$(git rev-parse refs/remotes/origin/master)" != "$commit" ]]; then
		printf '%s\n' '本地 master 与远端不一致或发布期间发生变化，请重新核对。' >&2
		exit 1
	fi
}

check_master

version_line=$(GOWORK=off go run ./cmd/whos-typing-cli --version)
case "$version_line" in
	"whos-typing-cli "*) version=${version_line#whos-typing-cli } ;;
	*) printf '无法读取 CLI 版本：%s\n' "$version_line" >&2; exit 1 ;;
esac
if [[ ! "$version" =~ ^[1-9][0-9]*$ ]]; then
	printf '版本格式无效：%s\n' "$version" >&2
	exit 1
fi
tag="v$version"

if git show-ref --verify --quiet "refs/tags/$tag"; then
	printf '本地标签已存在：%s\n' "$tag" >&2
	exit 1
fi
remote_tag=$(git ls-remote --tags origin "refs/tags/$tag")
if [[ -n "$remote_tag" ]]; then
	printf '远端标签已存在：%s\n' "$tag" >&2
	exit 1
fi

repo=$(gh repo view "$(git remote get-url origin)" --json nameWithOwner -q .nameWithOwner)
if gh release view "$tag" --repo "$repo" >/dev/null 2>&1; then
	printf 'Release 已存在，不覆盖已有发布物：%s\n' "$tag" >&2
	exit 1
fi
notes=(--generate-notes)
if [[ -n "${RELEASE_NOTES:-}" ]]; then
	test -s "$RELEASE_NOTES" || { echo '发布说明文件不存在或为空。' >&2; exit 1; }
	notes=(--notes-file "$RELEASE_NOTES")
fi

dmg="output/whos-typing-$version-$(go env GOARCH).dmg"
make package
bash scripts/verify-dmg.sh "$dmg" "$version"
digest="sha256:$(shasum -a 256 "$dmg" | cut -d ' ' -f 1)"
check_master
git tag "$tag" "$commit"
if ! git push origin "refs/tags/$tag:refs/tags/$tag"; then
	printf '推送失败，本地标签 %s 已创建；请先核对远端状态。\n' "$tag" >&2
	exit 1
fi
printf '已推送 %s，开始上传 %s，摘要为 %s\n' "$tag" "$dmg" "$digest"
gh release create "$tag" "$dmg" --repo "$repo" --verify-tag --draft \
	--title "Who's Typing $version" "${notes[@]}"
uploaded=$(gh release view "$tag" --repo "$repo" --json isDraft,assets \
	--jq "select(.isDraft and (.assets | length == 1)) | .assets[0] | select(.name == \"${dmg##*/}\") | .digest")
if [[ "$uploaded" != "$digest" ]]; then
	printf '草稿附件缺失或摘要不一致，未发布。请核对 %s 的标签和草稿。\n' "$tag" >&2
	exit 1
fi
gh release edit "$tag" --repo "$repo" --draft=false --latest
