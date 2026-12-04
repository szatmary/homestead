#!/bin/bash
# Runs the Go test suite on a remote Linux machine over SSH.
#
# Usage: scripts/remote-test.sh <ssh-host> [goarch]
#
# Test binaries are cross-compiled here (CGO_ENABLED=0), copied with each
# package's testdata into a fresh temporary directory in the host user's home
# directory, run there, and the directory is removed afterwards, however the
# script ends. The home directory, not /tmp: on a Pi, /tmp is a small tmpfs,
# which the binaries do not fit in. Nothing is installed on the host and
# nothing runs as root. The exit status is non-zero if any package fails.
set -euo pipefail

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
	echo "usage: $0 <ssh-host> [goarch]" >&2
	exit 2
fi
host=$1
arch=${2:-arm64}
module=$(go list -m)
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT

packages=$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./... | sed '/^$/d')
for pkg in $packages; do
	dir=${pkg#"$module"/}
	mkdir -p "$build/$dir"
	GOOS=linux GOARCH=$arch CGO_ENABLED=0 go test -c -o "$build/$dir/pkg.test" "./$dir"
	if [ -d "$dir/testdata" ]; then
		cp -R "$dir/testdata" "$build/$dir/"
	fi
done

remote=$(ssh -o BatchMode=yes "$host" 'mktemp -d "$HOME/homestead-test.XXXXXX"')
case $remote in
/*/homestead-test.*) ;;
*)
	echo "$0: mktemp -d on $host printed '$remote', not the path of a new directory" >&2
	exit 1
	;;
esac
# From here on the remote directory is removed however the script ends, a
# failed copy included; the remote script also removes it as it ends. A
# cleanup that fails is reported, and leaves the exit status as it was: under
# set -e, a command that fails in the trap would change it.
cleanup() {
	rm -rf "$build" || echo "$0: could not remove $build" >&2
	ssh -o BatchMode=yes "$host" "rm -rf '$remote'" || echo "$0: could not remove $remote on $host" >&2
}
trap cleanup EXIT
tar -C "$build" -cf - . | ssh -o BatchMode=yes "$host" "tar -C '$remote' -xf -"

# The remote script runs under bash explicitly so its behaviour does not depend
# on the host user's login shell.
ssh -o BatchMode=yes "$host" bash -s -- "$remote" <<'REMOTE'
set -u
root=$1
trap 'rm -rf "$root"' EXIT
status=0
cd "$root"
for test in $(find . -name pkg.test | sort); do
	dir=$(dirname "$test")
	echo "=== ${dir#./}"
	if ! (cd "$dir" && ./pkg.test -test.count=1 -test.timeout=5m); then
		status=1
	fi
done
exit $status
REMOTE
