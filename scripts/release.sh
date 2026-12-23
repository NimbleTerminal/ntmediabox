#!/usr/bin/env bash
# release.sh - cut a release of pkg/mediabox and the root module.
#
# Usage: task release VERSION=vX.Y.Z [NOTE="what is new"]
#
# Run it on main before pushing main. It tags pkg/mediabox/VERSION, makes the
# root module require that version, checks both, commits go.mod and tags
# VERSION. The checks read the new version from this checkout's own tag, so
# nothing has to be public first. If anything fails, it takes back what it did.
#
# This script commits and tags but never pushes; it prints the push commands.
set -euo pipefail

MODULE=nimbleterminal.dev/ntmediabox
SOURCE=https://github.com/NimbleTerminal/ntmediabox
VERSION=${1:-}
PKG_TAG=pkg/mediabox/$VERSION
NOTE=${NOTE:+: $NOTE}

fail() {
	echo "release: $*" >&2
	exit 1
}

if [[ ! "$VERSION" =~ ^v[01]\.[0-9]+\.[0-9]+$ ]]; then
	echo "usage: task release VERSION=vX.Y.Z [NOTE=\"what is new\"] (v0 or v1, got '$VERSION')" >&2
	exit 2
fi
cd "$(git rev-parse --show-toplevel)"

[[ $(git branch --show-current) == main ]] || fail 'switch to main first'
[[ -z $(git status --porcelain) ]] || fail "the working tree is not clean:
$(git status --short)"
if grep -n ' => ' go.mod; then fail 'go.mod has a replace directive, which consumers would not get'; fi
remote_tags=$(git ls-remote --tags origin) || fail 'cannot read the tags on origin'
for tag in "$PKG_TAG" "$VERSION"; do
	if git rev-parse -q --verify "refs/tags/$tag" > /dev/null; then fail "tag $tag already exists"; fi
	if grep -q "refs/tags/$tag\$" <<< "$remote_tags"; then fail "tag $tag already exists on origin"; fi
done
git fetch -q --tags origin main # Go also reads the version pinned so far
git merge-base --is-ancestor FETCH_HEAD HEAD || fail 'main lacks commits that are on origin/main; pull first'

START=$(git rev-parse HEAD)
SCRATCH=$(mktemp -d "${TMPDIR:-/tmp}/ntmediabox-release.XXXXXX")
committed=false tagged=false finished=false
cleanup() {
	rm -rf "$SCRATCH"
	if $finished; then return; fi
	if $committed; then git reset -q --soft "$START"; fi
	git restore -q --source="$START" --staged --worktree go.mod go.sum
	if $tagged; then git tag -d "$PKG_TAG" > /dev/null; fi
	echo 'release: stopped; no commit or tag was left behind' >&2
}
trap cleanup EXIT

git tag -a "$PKG_TAG" -m "pkg/mediabox $VERSION$NOTE"
tagged=true

# Go reads this module from the local repository, by its real address. The
# separate module cache keeps an unpublished version out of the normal one;
# other modules still come from there.
GOPROXY="file://$(go env GOMODCACHE)/cache/download,$(go env GOPROXY)"
GIT_CONFIG_KEY_0="url.file://$(cd "$(git rev-parse --git-common-dir)" && pwd -P).insteadOf"
export GOPROXY GOMODCACHE="$SCRATCH/modcache" GOFLAGS="${GOFLAGS:-} -modcacherw"
export GONOPROXY=$MODULE GONOSUMDB=$MODULE
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0=$SOURCE

echo "release: requiring $MODULE/pkg/mediabox $VERSION"
GOWORK=off go get "$MODULE/pkg/mediabox@$VERSION"
GOWORK=off go mod tidy
echo 'release: checking what consumers get'
task check-published
echo 'release: running the full preflight'
task ci

git commit -q -m "build: pin pkg/mediabox $VERSION" go.mod go.sum
committed=true
git tag -a "$VERSION" -m "$VERSION$NOTE"
finished=true

cat <<EOF

Tagged $PKG_TAG on $(git rev-parse --short "$START") and $VERSION on $(git rev-parse --short HEAD). Nothing is pushed.

Push main and the pkg/mediabox tag together; CI fails if main goes first:
  git push --atomic origin main $PKG_TAG
When CI is green, push the root tag:
  git push origin $VERSION
EOF
