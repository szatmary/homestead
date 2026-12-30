#!/bin/bash
# Prints the licenses of the code by others that is built into the programs
# for the systems given, as OS-ARCH, and into their web page. It fails if a
# module has no license file. Run it once web/node_modules is there.
set -euo pipefail

section() {
	printf '\n================================================================\n%s\n\n' "$1"
}

modules() {
	for system in "$@"; do
		GOOS=${system%-*} GOARCH=${system#*-} go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/...
	done | sort -u
}

echo "Homestead contains the following code by others, under these licenses."

modules "$@" | while read -r module dir; do
	[ -n "$module" ] || continue # a package of Homestead's, or of Go's
	title=$module
	# Go's own license is the same text.
	[ "$module" != golang.org/x/sys ] || title="$module, and Go and its standard library"
	section "$title"
	cat "$dir"/LICENSE*
	for notice in "$dir"/NOTICE*; do
		[ ! -e "$notice" ] || { echo; cat "$notice"; }
	done
done

section "svelte (npm)"
cat web/node_modules/svelte/LICENSE.md

# These packages name their license and hold no copy of it.
section "@connectrpc/connect, @connectrpc/connect-web (npm): Apache-2.0
@bufbuild/protobuf (npm): Apache-2.0 AND BSD-3-Clause, the latter as google.golang.org/protobuf above"
cat LICENSE
