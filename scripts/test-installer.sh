#!/bin/bash
# Runs the installer of the release in bin/release on this machine, as CI does
# on a fresh one: it must install Homestead and start a cluster, and, run
# again, update it and leave it in that cluster. Build the release for it with
#
#   make release RELEASE_URL=http://127.0.0.1:18099
#
# It changes the machine for good, so it is for a machine that is thrown away.
set -euo pipefail
cd "$(dirname "$0")/.."

[ "${CI:-}" = true ] || { echo "test-installer.sh installs Homestead on this machine: run it in CI only" >&2; exit 1; }

url=http://127.0.0.1:18099
python3 -m http.server 18099 --bind 127.0.0.1 --directory bin/release &
trap 'kill %1' EXIT
curl -fsS --retry 20 --retry-delay 1 --retry-connrefused -o /dev/null "$url/SHA256SUMS"

# member prints the first line of homestead status, which must be a member's.
member() {
	local status
	status=$(sudo /usr/local/bin/homestead status)
	grep -m 1 "^This node: .*, a MEMBER$" <<<"$status"
}

curl -fsSL "$url/install.sh" | sh
installed=$(member)
curl -fsSL "$url/install.sh" | sh
updated=$(member)
[ "$installed" = "$updated" ] || { echo "the update changed the node: it was \"$installed\", and is \"$updated\"" >&2; exit 1; }
echo "Installed, then updated: $updated"
