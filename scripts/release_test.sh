#!/usr/bin/env bash
# 使用临时 Git 仓库和模拟的打包、校验、GitHub 命令验证本地发布。
set -euo pipefail

project_dir=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/whos-typing-release-test.XXXXXX")
trap 'rm -rf "$test_dir"' EXIT
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null

origin="$test_dir/origin.git"
work="$test_dir/work"
other="$test_dir/other"
mkdir -p "$test_dir/bin"
cat > "$test_dir/bin/go" <<'EOF'
#!/bin/sh
if [ "$1" = env ]; then echo arm64; exit 0; fi
printf 'whos-typing-cli %s\n' "${WT_TEST_VERSION:-3}"
EOF
export WT_LOG="$test_dir/log"
cat > "$test_dir/bin/make" <<'EOF'
#!/bin/sh
set -eu
test "$1" = package
echo package >> "$WT_LOG"
mkdir -p output
echo test > "output/whos-typing-$WT_TEST_VERSION-arm64.dmg"
EOF
cat > "$test_dir/bin/gh" <<'EOF'
#!/bin/sh
set -eu
case "$1 $2" in
	'repo view') echo owner/repo ;;
	'release view')
		if [ "${WT_FAIL:-}" = exists ]; then exit 0; fi
		case " $* " in *" --json "*) ;; *) exit 1 ;; esac
		echo digest >> "$WT_LOG"
		if [ "${WT_FAIL:-}" = digest ]; then echo wrong; exit 0; fi
		printf 'sha256:'; shasum -a 256 "output/whos-typing-$WT_TEST_VERSION-arm64.dmg" | cut -d ' ' -f 1 ;;
	'release create')
		test "$3" = "v$WT_TEST_VERSION"
		test -f "$4"
		case " $* " in *" --draft "*) ;; *) exit 1 ;; esac
		case " $* " in *" --verify-tag "*) ;; *) exit 1 ;; esac
		echo upload >> "$WT_LOG" ;;
	'release edit') echo publish >> "$WT_LOG" ;;
	*) exit 1 ;;
esac
EOF
chmod +x "$test_dir/bin/"*
export PATH="$test_dir/bin:$PATH"
unset RELEASE_NOTES

git init --bare --initial-branch=master -q "$origin"
git init --initial-branch=master -q "$work"
mkdir -p "$work/scripts"
cp "$project_dir/scripts/release.sh" "$work/scripts/"
echo /output/ > "$work/.gitignore"
cat > "$work/scripts/verify-dmg.sh" <<'EOF'
set -eu
test -f "$1"
test "$2" = "$WT_TEST_VERSION"
echo verify >> "$WT_LOG"
if [[ ${WT_FAIL:-} == verify ]]; then echo 校验失败; exit 1; fi
EOF
git -C "$work" add scripts .gitignore
git -C "$work" -c user.name=Test -c user.email=test@example.invalid commit -q -m fixture
git -C "$work" remote add origin "$origin"
git -C "$work" push -q --set-upstream origin master

assert_fails() {
	local expected=$1
	if (cd "$work" && bash scripts/release.sh) >"$test_dir/result" 2>&1; then
		printf '发布应当失败：%s\n' "$expected" >&2
		exit 1
	fi
	case "$(cat "$test_dir/result")" in
		*"$expected"*) ;;
		*) cat "$test_dir/result" >&2; exit 1 ;;
	esac
}

: > "$work/untracked"
assert_fails '工作区有未提交改动'
rm "$work/untracked"

git -C "$work" checkout -qb other-branch
assert_fails '请在 master 分支'
git -C "$work" checkout -q master

git clone -q "$origin" "$other"
printf '%s\n' newer > "$other/change"
git -C "$other" add change
git -C "$other" -c user.name=Test -c user.email=test@example.invalid commit -q -m newer
git -C "$other" push -q origin master
assert_fails '本地 master 与远端不一致'
git -C "$work" reset --hard -q origin/master

git -C "$other" tag v3
git -C "$other" push -q origin refs/tags/v3
assert_fails '远端标签已存在'

export WT_TEST_VERSION=4
git -C "$work" tag v4
assert_fails '本地标签已存在'
git -C "$work" tag -d v4 >/dev/null

for WT_TEST_VERSION in invalid 0 03 3.0.0 -1; do
	export WT_TEST_VERSION
	assert_fails '版本格式无效'
done

export WT_TEST_VERSION=5
WT_FAIL=exists assert_fails 'Release 已存在'
WT_FAIL=verify assert_fails '校验失败'
test -z "$(git -C "$work" tag -l v5)"
test -z "$(git --git-dir="$origin" tag -l v5)"
: > "$WT_LOG"
(cd "$work" && bash scripts/release.sh) >"$test_dir/result" 2>&1
test "$(git --git-dir="$origin" rev-parse refs/tags/v5)" = "$(git -C "$work" rev-parse HEAD)"
test "$(paste -sd, "$WT_LOG")" = package,verify,upload,digest,publish

export WT_TEST_VERSION=6
: > "$WT_LOG"
WT_FAIL=digest assert_fails '摘要不一致'
test "$(paste -sd, "$WT_LOG")" = package,verify,upload,digest
printf '%s\n' '本地发布、标签推送和草稿校验测试通过。'
