#!/bin/bash
# Makes releases of this source, for this machine's system alone, that nodes
# take from URL and that a key of their own signs:
#
#   make-test-releases.sh DIR URL TAG...
#
# Serve DIR/www at URL. The last TAG is the newest release. The key and the
# address are changed in a clone of the last commit, DIR/src: the product has no
# switch for either. The web page is the one that make web built here.
set -euo pipefail
cd "$(dirname "$0")/.."

[ $# -ge 3 ] || { echo "usage: make-test-releases.sh DIR URL TAG..." >&2; exit 2; }
[ -f web/dist/index.html ] || { echo "make-test-releases.sh needs the web page: run make web" >&2; exit 1; }
mkdir -p "$1/www/download" "$1/www/latest"
dir=$(cd "$1" && pwd) url=$2
shift 2

git clone -q . "$dir/src"
cp -R web/dist web/node_modules "$dir/src/web/"
cd "$dir/src"
git config user.name test
git config user.email test@example.invalid

key=$(go run ./scripts/sign-release new-key "$dir/signing.key")
# replace has the sed command $2 change the file $1, which then holds $3.
replace() {
	sed "$2" "$1" >"$dir/changed"
	cat "$dir/changed" >"$1"
	grep -qF "$3" "$1" || { echo "make-test-releases.sh didn't change $1: it isn't as it expects" >&2; exit 1; }
}
replace internal/release/keys.go "s|^\([[:space:]]*\)\"[A-Za-z0-9+/=]*\",\$|\1\"$key\",|" "$key"
replace internal/release/fetch.go "s|\"https://github.com/szatmary/homestead/releases\"|\"$url\"|" "\"$url\""
git commit -qam "Releases for a test"

arch=$(go env GOARCH)
systems=linux-$arch
[ "$(go env GOOS)" = linux ] || systems="$systems darwin-$arch"
for tag in "$@"; do
	# A commit of its own: Go names a build after the highest tag of its commit.
	git commit -q --allow-empty -m "$tag"
	git tag "$tag"
	rm -rf bin
	make -o web release SYSTEMS="$systems" RELEASE_URL="$url/download/$tag"
	go run ./scripts/sign-release sign "$dir/signing.key" bin/release "$tag"
	mv bin/release "$dir/www/download/$tag"
done
ln -s "../download/$tag" "$dir/www/latest/download"
