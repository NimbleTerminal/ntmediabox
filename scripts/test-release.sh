#!/usr/bin/env bash
# Exercise scripts/release.sh on tiny modules, real Git tags and a local origin.
# Needs the network once, to read the go-import page of nimbleterminal.dev.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
SOURCE=$PWD
SCRATCH=$(mktemp -d "${TMPDIR:-/tmp}/ntmediabox-release-test.XXXXXX")
SCRATCH=$(cd "$SCRATCH" && pwd -P)
trap 'chmod -R u+w "$SCRATCH"; rm -rf "$SCRATCH"' EXIT
REPO=$SCRATCH/repo
ORIGIN=$SCRATCH/origin.git
LOG=$SCRATCH/release.log
MODULE=nimbleterminal.dev/ntmediabox
# Fixture versions must never exist for real, or a cache could mix the two.
OLD=v0.998.0
RELEASE=v0.999.0
PKG=pkg/mediabox/$RELEASE

# A module cache of its own: these versions must not reach the normal one, even
# if the script under test gets that wrong.
export GOWORK='' GOFLAGS=-modcacherw CGO_ENABLED=0 GOMODCACHE=$SCRATCH/cache
export GIT_CONFIG_GLOBAL=$SCRATCH/gitconfig GIT_CONFIG_NOSYSTEM=1
git config --global user.name 'Release test'
git config --global user.email release-test@example.invalid
git config --global init.defaultBranch main
git config --global advice.detachedHead false

# The fixture has no linter or sandbox: this stands in for `task`, and does for
# real the one check that the release depends on.
mkdir "$SCRATCH/bin"
cat > "$SCRATCH/bin/task" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$TASK_LOG"
[[ "$*" != "${FAIL_TASK:-}" ]] || { echo "stub: $* fails"; exit 1; }
if [[ "$*" == check-published ]]; then GOWORK=off go vet ./...; fi
EOF
chmod +x "$SCRATCH/bin/task"
export PATH=$SCRATCH/bin:$PATH TASK_LOG=$SCRATCH/tasks.log

fail() {
	echo "FAIL: $*" >&2
	sed 's/^/    /' "$LOG" >&2
	exit 1
}

# fixture makes a repository whose root needs a pkg/mediabox symbol that is not
# in the published version, as happens before every release that adds one.
fixture() {
	chmod -R u+w "$REPO" "$ORIGIN" 2>/dev/null || true
	rm -rf "$REPO" "$ORIGIN" "$TASK_LOG"
	git init -q --bare "$ORIGIN"
	git init -q "$REPO"
	cd "$REPO"
	git remote add origin "$ORIGIN"
	mkdir -p pkg/mediabox scripts
	cp "$SOURCE/scripts/release.sh" scripts/
	printf 'module %s/pkg/mediabox\n\ngo 1.26.0\n' "$MODULE" > pkg/mediabox/go.mod
	printf 'package mediabox\n\nconst Old = 1\n' > pkg/mediabox/box.go
	printf 'license\n' > pkg/mediabox/LICENSE
	printf 'module %s\n\ngo 1.26.0\n\nrequire %s/pkg/mediabox %s\n' "$MODULE" "$MODULE" "$OLD" > go.mod
	printf '%s/pkg/mediabox %s h1:old\n' "$MODULE" "$OLD" > go.sum
	printf 'package ntmediabox\n\nimport "%s/pkg/mediabox"\n\nconst Old = mediabox.Old\n' "$MODULE" > box.go
	printf 'go 1.26.0\n\nuse (\n\t.\n\t./pkg/mediabox\n)\n' > go.work
	git add -A
	git commit -qm 'published'
	git tag "pkg/mediabox/$OLD"
	git push -q -u origin main "pkg/mediabox/$OLD"
	git tag -d "pkg/mediabox/$OLD" > /dev/null # a checkout may lack earlier tags
	printf 'package mediabox\n\nconst (\n\tOld = 1\n\tNew = 2\n)\n' > pkg/mediabox/box.go
	printf 'package ntmediabox\n\nimport "%s/pkg/mediabox"\n\nconst New = mediabox.New\n' "$MODULE" > box.go
	git commit -qam 'feat: add New'
	CODE=$(git rev-parse HEAD)
}

release() { ./scripts/release.sh "$@" > "$LOG" 2>&1; }

# refused WHY PATTERN ARGS...: the release must stop, say why, and leave nothing.
refused() {
	local why=$1 pattern=$2 head status tags
	shift 2
	head=$(git rev-parse HEAD) status=$(git status --porcelain) tags=$(git tag -l "*$RELEASE")
	if release "$@"; then fail "$why: released anyway"; fi
	grep -q -- "$pattern" "$LOG" || fail "$why: the message does not say '$pattern'"
	[[ $(git rev-parse HEAD) == "$head" ]] || fail "$why: left a commit"
	[[ $(git status --porcelain) == "$status" ]] || fail "$why: left changed files"
	[[ $(git tag -l "*$RELEASE") == "$tags" ]] || fail "$why: left a tag"
	echo "PASS: refuses $why"
}

fixture
before=$(git ls-remote origin)
NOTE='adds New' release "$RELEASE" || fail 'the release failed'
[[ $(git ls-remote origin) == "$before" ]] || fail 'the script pushed something'
[[ $(git rev-parse "$PKG^{commit}") == "$CODE" ]] || fail "$PKG is not on the code it releases"
[[ $(git rev-parse "$RELEASE^{commit}") == $(git rev-parse HEAD) ]] || fail "$RELEASE is not on the last commit"
[[ $(git rev-parse HEAD~1) == "$CODE" ]] || fail 'more than one commit was added'
[[ $(git log -1 --format=%s) == "build: pin pkg/mediabox $RELEASE" ]] || fail 'wrong commit subject'
[[ $(git diff --name-only HEAD~1 | xargs) == 'go.mod go.sum' ]] || fail 'the commit changes other files'
[[ $(git cat-file -t "$PKG") == tag && $(git cat-file -t "$RELEASE") == tag ]] || fail 'the tags are not annotated'
[[ $(git tag -l --format='%(contents:subject)' "$RELEASE") == "$RELEASE: adds New" ]] || fail 'the note is not in the root tag'
[[ $(git tag -l --format='%(contents:subject)' "$PKG") == "pkg/mediabox $RELEASE: adds New" ]] || fail 'the note is not in the pkg tag'
[[ -z $(git status --porcelain) ]] || fail 'the tree is not clean'
[[ $(xargs < "$TASK_LOG") == 'check-published ci' ]] || fail 'a check was skipped'
cached=$(go env GOMODCACHE)/cache/download/$MODULE/pkg/mediabox/@v/$RELEASE.zip
[[ ! -e "$cached" ]] || fail "an unpublished version is in the normal module cache: $cached"
echo 'PASS: commits and tags locally, and pushes nothing'

# The printed commands are the product: run them as printed, in order.
grep -E '^  git push ' "$LOG" > "$SCRATCH/push.sh" || fail 'no push commands were printed'
[[ $(wc -l < "$SCRATCH/push.sh") -eq 2 ]] || fail 'expected two push commands'
bash -e <(sed -n 1p "$SCRATCH/push.sh") >> "$LOG" 2>&1 || fail 'the first push failed'
[[ $(git ls-remote origin refs/heads/main | cut -f1) == $(git rev-parse HEAD) ]] || fail 'the first push leaves out main'
[[ -n $(git ls-remote origin "refs/tags/$PKG") ]] || fail "the first push leaves out $PKG"
[[ -z $(git ls-remote origin "refs/tags/$RELEASE") ]] || fail "$RELEASE goes out before CI has run"
bash -e <(sed -n 2p "$SCRATCH/push.sh") >> "$LOG" 2>&1 || fail 'the second push failed'
[[ -n $(git ls-remote origin "refs/tags/$RELEASE") ]] || fail "the second push leaves out $RELEASE"
echo 'PASS: the printed commands push main with the pkg tag, then the root tag'

# What CI does next: a fresh clone, no workspace, an empty module cache.
git clone -q "$ORIGIN" "$SCRATCH/ci"
if ! (
	cd "$SCRATCH/ci"
	export GOWORK=off GOFLAGS=-modcacherw GOMODCACHE=$SCRATCH/ci-cache GOPROXY=direct GONOSUMDB=$MODULE
	export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="url.file://$ORIGIN.insteadOf" GIT_CONFIG_VALUE_0=https://github.com/NimbleTerminal/ntmediabox
	go vet -mod=readonly ./... && go mod verify
) > "$LOG" 2>&1; then
	fail 'a fresh clone does not build against the pushed tag'
fi
echo 'PASS: a fresh clone builds against the pushed tag'

refused 'a version already tagged here' 'already exists' "$RELEASE"
git tag -d "$RELEASE" "$PKG" > /dev/null
refused 'a version already tagged on origin' 'already exists on origin' "$RELEASE"

fixture
refused 'a missing version' 'usage' ''
refused 'a malformed version' 'usage' 0.999.0
refused 'a version above v1, which needs another module path' 'usage' v2.0.0
echo stray > stray.txt
refused 'an unclean tree' 'not clean' "$RELEASE"
rm stray.txt
printf '\nreplace %s/pkg/mediabox => ./pkg/mediabox\n' "$MODULE" >> go.mod
git commit -qam 'replace'
refused 'a replace directive' 'replace directive' "$RELEASE"
git reset -q --hard HEAD~1
git switch -qc side
refused 'a branch other than main' 'main' "$RELEASE"
git switch -q main
FAIL_TASK=check-published refused 'a failing published check' 'stub: check-published fails' "$RELEASE"
FAIL_TASK=ci refused 'a failing preflight' 'stub: ci fails' "$RELEASE"
# shellcheck disable=SC2016 # $1 belongs to the hook
printf '#!/bin/sh\n[ "$1" != prepared ] || ! grep -q " refs/tags/%s$"\n' "$RELEASE" > .git/hooks/reference-transaction
chmod +x .git/hooks/reference-transaction
refused 'a root tag that cannot be made, after the commit' 'aborted' "$RELEASE"
rm .git/hooks/reference-transaction
release "$RELEASE" || fail 'a release after a failed one does not work'
echo 'PASS: a failed release can be run again'

fixture
git clone -q "$ORIGIN" "$SCRATCH/other"
git -C "$SCRATCH/other" commit -q --allow-empty -m 'someone else'
git -C "$SCRATCH/other" push -q origin main
refused 'a main without the commits on origin' 'origin/main' "$RELEASE"
