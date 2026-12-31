#!/bin/bash
# Builds a release on this Mac, signs it, and publishes it on GitHub:
#
#   scripts/publish-release.sh TAG
#
# Whoever holds the GitHub account must not be able to have their programs
# signed. So nothing that is only on GitHub is built or signed. TAG must be in
# this clone already, on its main: the script fetches nothing. It builds the
# tag's commit in a new clone of this one, with make release, and what it built
# is what it signs and uploads. It asks GitHub two things: that its TAG is the
# same commit, as the source shown there would otherwise be another, and that
# release.yml's checks of it passed.
#
# The files go up as a draft, the signature with them, and the draft is made
# public last, once its files, downloaded again, are the ones built here. A run
# that fails can be run again: it replaces the draft. The build stays in the
# system's temporary folder, and the script says where.
#
# GitHub's latest release, which the installer's address leads to, becomes this
# one only if no public release is newer: a patch of an older line doesn't.
#
# The key is in ~/.config/homestead-release/signing.key. To make one:
#
#   go run ./scripts/sign-release new-key ~/.config/homestead-release/signing.key
#
# That prints its public half, which goes in internal/release/keys.go.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "publish-release.sh: $1" >&2
	exit 1
}

[ $# -eq 1 ] || { echo "usage: scripts/publish-release.sh TAG" >&2; exit 2; }
tag=$1
case $tag in
*[!A-Za-z0-9.-]*) fail "$tag is not a version, as v0.2.0 is" ;;
v[0-9]*) ;;
*) fail "$tag is not a version, as v0.2.0 is" ;;
esac
repo=szatmary/homestead
key=$HOME/.config/homestead-release/signing.key
[ -f "$key" ] || fail "there is no signing key at $key"

commit=$(git rev-parse --quiet --verify "refs/tags/$tag^{commit}") || fail "this clone has no tag $tag"
git merge-base --is-ancestor "$commit" refs/heads/main || fail "$tag is not on this clone's main"

# An annotated tag is listed twice, the second time, with ^{}, as its commit.
listed=$(git ls-remote "https://github.com/$repo.git" "refs/tags/$tag" "refs/tags/$tag^{}")
there=$(awk -v tag="refs/tags/$tag" '$2 == tag || $2 == tag "^{}" { commit = $1 } END { print commit }' <<<"$listed")
[ -n "$there" ] || fail "$tag is not on GitHub: push it first"
[ "$there" = "$commit" ] || fail "$tag is another commit on GitHub: $there, not $commit"

checks=$(gh run list --repo "$repo" --workflow release.yml --event push --branch "$tag" --commit "$commit" --limit 1 --json conclusion --jq '.[].conclusion')
[ "$checks" = success ] || fail "GitHub's checks of $tag did not pass: ${checks:-not run, or still running}"

# Whether each release of the tag that is on GitHub is a draft, one a line.
drafts=$(gh release list --repo "$repo" --limit 1000 --json tagName,isDraft --jq ".[] | select(.tagName == \"$tag\") | .isDraft")
case $drafts in
*false*) fail "$tag is public already" ;;
esac

tmp=$(mktemp -d "${TMPDIR:-/tmp}/homestead-release.XXXXXX")
source=$tmp/homestead
echo "Building $tag in $source"
git clone --quiet --no-checkout . "$source"
git -C "$source" checkout --quiet --detach "$commit"

# build runs a command in the new clone with none of this shell's settings, nor
# those of go env -w and ~/.npmrc, which could turn a check off. Go then takes
# only modules that match go.sum, and checks a toolchain it downloads against
# Go's checksum database. make release runs npm ci, which takes only packages
# that match package-lock.json.
build() {
	(cd "$source" && env -i HOME="$HOME" PATH="$PATH" TMPDIR="${TMPDIR:-/tmp}" \
		GOENV=off GOWORK=off GOFLAGS=-mod=readonly GOSUMDB=sum.golang.org GOTOOLCHAIN=auto \
		npm_config_userconfig=/dev/null "$@")
}
build make release RELEASE_URL="https://github.com/$repo/releases/download/$tag"
build go run ./scripts/sign-release sign "$key" bin/release "$tag"

# A run that failed left a draft.
for _ in $drafts; do
	gh release delete "$tag" --repo "$repo" --yes
done
gh release create "$tag" --repo "$repo" --draft --verify-tag --title "Homestead $tag" --generate-notes "$source"/bin/release/*

mkdir "$tmp/draft"
gh release download "$tag" --repo "$repo" --dir "$tmp/draft"
diff -r "$source/bin/release" "$tmp/draft" >&2 || fail "the draft's files, in $tmp/draft, are not the ones built here: it stays a draft"

case $tag in
*-*) kind=--prerelease ;;
*)
	public=$(gh release list --repo "$repo" --limit 1000 --json tagName,isDraft,isPrerelease --jq '.[] | select(.isDraft or .isPrerelease | not) | .tagName')
	newest=$(printf '%s\n' "$public" "$tag" | sort -V | tail -n 1)
	kind=--latest=false
	[ "$newest" != "$tag" ] || kind=--latest
	;;
esac
gh release edit "$tag" --repo "$repo" --draft=false "$kind"
echo "Published Homestead $tag, built and signed here."
