#!/bin/bash
# Signs a release and makes it public: scripts/publish-release.sh TAG
#
# release.yml has made a draft of the release on GitHub. This runs on the Mac
# that holds the signing key, in a clone of the repository with TAG checked
# out. It checks that the tag is on main, that GitHub's checks of it passed,
# and that the draft's archives are of this version and are those its manifest,
# release.json, names. It then signs the manifest, uploads the signature, and
# publishes. Until the last step nothing is public, and it can be run again.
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
key=$HOME/.config/homestead-release/signing.key

# A tag that is another commit here than on GitHub fails the fetch.
git fetch --quiet origin main
git fetch --quiet origin "refs/tags/$tag:refs/tags/$tag" || fail "$tag is not on GitHub, or is another commit there"
commit=$(git rev-parse --verify "refs/tags/$tag^{commit}")
git merge-base --is-ancestor "$commit" origin/main || fail "$tag is not on main"
[ "$(git rev-parse HEAD)" = "$commit" ] || fail "check out $tag first: git checkout $tag"
[ -z "$(git status --porcelain)" ] || fail "this clone has uncommitted changes"

draft=$(gh release view "$tag" --json isDraft --jq .isDraft)
[ "$draft" = true ] || fail "$tag is public already"

# The newest run of release.yml for the tag, whose first job is every check.
checks=$(gh run list --workflow release.yml --event push --branch "$tag" --commit "$commit" --limit 1 --json conclusion --jq '.[].conclusion')
[ "$checks" = success ] || fail "GitHub's checks of $tag did not pass: ${checks:-not run, or still running}"

tmp=$(mktemp -d "${TMPDIR:-/tmp}/homestead-release.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
gh release download "$tag" --dir "$tmp"
(cd "$tmp" && shasum -a 256 --check --quiet SHA256SUMS) || fail "the draft's archives don't match its SHA256SUMS"
go run ./scripts/sign-release sign "$key" "$tmp" "$tag"

# --clobber: a run that failed after this step left a signature.
gh release upload "$tag" "$tmp/release.json.sig" --clobber
case $tag in
*-*) gh release edit "$tag" --draft=false --prerelease ;;
*) gh release edit "$tag" --draft=false --latest ;;
esac
echo "Published Homestead $tag, signed."
