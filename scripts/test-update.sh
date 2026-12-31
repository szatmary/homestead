#!/bin/bash
# Has this machine's Homestead update itself, as CI does on a fresh machine once
# test-installer.sh has started a cluster there: homestead update --yes takes it
# from one release to the next, through the real daemon, homestead-fix as root,
# and systemd or launchd. It needs the web page, which make release built.
#
# It changes the machine for good, so it is for a machine that is thrown away.
set -euo pipefail
cd "$(dirname "$0")/.."

[ "${CI:-}" = true ] || { echo "test-update.sh installs Homestead on this machine: run it in CI only" >&2; exit 1; }

fail() {
	echo "test-update.sh: $1" >&2
	exit 1
}

case $(uname -s) in
Linux)
	helper=/usr/local/libexec/homestead-fix owner="4750 root:homestead"
	data=/var/lib/homestead copies=/var/lib/homestead-fix/update
	mode() { sudo stat -c '%a %U:%G' "$1"; }
	log() { sudo journalctl --no-pager -n 100 -u homestead -u homestead-update; }
	;;
Darwin)
	helper=/Library/PrivilegedHelperTools/homestead-fix owner="4750 root:_homestead"
	data="/Library/Application Support/Homestead" copies=/var/db/homestead-fix/update
	mode() { sudo stat -f '%Mp%Lp %Su:%Sg' "$1"; }
	log() { sudo tail -n 100 /Library/Logs/Homestead/homestead.log /Library/Logs/Homestead/homestead.crash.log; }
	;;
esac

old=v0.9.0 new=v0.9.1
url=http://127.0.0.1:18099
dir=$(mktemp -d)
scripts/make-test-releases.sh "$dir" "$url" $old $new
python3 -m http.server 18099 --bind 127.0.0.1 --directory "$dir/www" &
server=$!
trap 'status=$?; [ $status = 0 ] || log || true; kill $server' EXIT
curl -fsS --retry 20 --retry-delay 1 --retry-connrefused -o /dev/null "$url/latest/download/release.json"

# hs runs the installed homestead, with a login of its own.
hs() { HOME=$dir XDG_CONFIG_HOME=$dir /usr/local/bin/homestead "$@"; }

# member prints the first line of homestead status, which must be a member's.
member() {
	local status
	status=$(sudo /usr/local/bin/homestead status)
	grep -m 1 "^This node: .*, a MEMBER$" <<<"$status"
}

curl -fsSL "$url/download/$old/install.sh" | sh
before=$(member)
fingerprint=$(sudo /usr/local/bin/homestead status | sed -n 's/^Cluster CA fingerprint: //p')
# The daemon has just started: the node may not lead yet.
tries=1
until hs login https://127.0.0.1:7443 --ca-fingerprint "$fingerprint" && hs update check; do
	[ $tries -lt 60 ] || fail "the cluster can't check for updates"
	tries=$((tries + 1))
	sleep 2
done
hs update --yes

after=$(member)
[ "$before" = "$after" ] || fail "the update changed the node: it was \"$before\", and is \"$after\""
mkdir "$dir/new"
tar -xzf "$dir/www/download/$new/homestead-$(go env GOOS)-$(go env GOARCH).tar.gz" -C "$dir/new"
for program in "$dir"/new/homestead*; do
	sudo cmp "$program" "/usr/local/bin/${program##*/}"
done
sudo cmp "$dir/new/homestead-fix" "$helper"
[ "$(mode "$helper")" = "$owner" ] || fail "$helper is $(mode "$helper"), not $owner"
for left in /usr/local/bin/.homestead* "$data/update" "$copies"; do
	! sudo test -e "$left" || fail "the update left $left"
done
echo "Updated itself from $old to $new: $after"
