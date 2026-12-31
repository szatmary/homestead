#!/bin/sh
# Homestead's installer, which also updates. Every machine runs the same one.
# The first machine of a cluster:
#
#   curl -fsSL https://github.com/szatmary/homestead/releases/latest/download/install.sh | sh
#
# Every other machine:
#
#   curl -fsSL https://github.com/szatmary/homestead/releases/latest/download/install.sh | sh -s -- --join [ADDRESS]
#
# It makes this machine run this release, as a system service, in a cluster:
#   1. It downloads this release's archive for this machine, and checks it
#      against the release's SHA256SUMS.
#   2. It copies the archive's programs to a new folder in /usr/local/bin, and
#      runs homestead install --put there, which puts them in /usr/local/bin,
#      and sets up the service, or restarts it on the new programs.
#   3. A machine in no cluster then gets what containers need, such as Podman
#      (homestead fix), and starts a new cluster (homestead init). With --join
#      it joins one instead (homestead join): the one cluster on the local
#      network, or the cluster of the member at ADDRESS, HOST:PORT. A machine
#      in a cluster stays in it. So running the installer again, either way,
#      only updates.
#
# Everything runs in main, which the last line calls, so a download cut
# short runs nothing.
set -eu

# release_url is where the installer downloads from: its own release. make
# release sets it; the installer's source names none.
release_url=

bin_dir=/usr/local/bin
bin=$bin_dir/homestead

usage="usage: install.sh [--join [ADDRESS]]"

fail() {
	printf 'homestead installer: %s\n' "$1" >&2
	exit 1
}

say() {
	printf '%s\n' "$1"
}

# as_root runs its arguments as root: through sudo, unless this is root.
as_root() {
	if [ "$(id -u)" -eq 0 ]; then
		"$@"
	else
		sudo "$@"
	fi
}

# parse reads the installer's arguments into join and address.
parse() {
	join=false
	address=
	case $# in
	0) ;;
	1 | 2)
		case $1 in
		-h | --help)
			say "$usage"
			exit 0
			;;
		--join) join=true ;;
		*) fail "$usage" ;;
		esac
		if [ $# -eq 2 ]; then
			address=$2
		fi
		;;
	*) fail "$usage" ;;
	esac
}

# platform sets what differs between the platforms: the system's name in the
# release's archives, the programs its archive holds, root's group, the
# service's file, and where its log is.
platform() {
	os=$(uname -s)
	arch=$(uname -m)
	# A 32-bit system can run on a 64-bit kernel, and an Intel shell on Apple
	# silicon.
	if [ "$os" = Linux ] && [ "$(getconf LONG_BIT)" = 32 ]; then
		arch="32-bit $arch"
	elif [ "$os" = Darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
		arch=arm64
	fi
	case $os/$arch in
	Linux/aarch64) system=linux-arm64 ;;
	Linux/x86_64) system=linux-amd64 ;;
	Darwin/arm64) system=darwin-arm64 ;;
	Darwin/x86_64) system=darwin-amd64 ;;
	"Linux/32-bit "*)
		fail "this machine runs 32-bit Linux, and Homestead needs 64-bit: on a Raspberry Pi, install the 64-bit Raspberry Pi OS"
		;;
	*) fail "Homestead runs on Linux and macOS, on arm64 or amd64, not on $os ($arch)" ;;
	esac
	case $os in
	Linux)
		programs="homestead homestead-fix"
		group=root
		unit=/etc/systemd/system/homestead.service
		log="journalctl -u homestead.service"
		;;
	Darwin)
		programs="homestead homestead-fix homestead-linux"
		group=wheel
		unit=/Library/LaunchDaemons/org.homestead.daemon.plist
		log=/Library/Logs/Homestead/homestead.log
		;;
	esac
}

# check_machine refuses a machine that Homestead's daemon would not run on: its
# name must be one that <name>.local can hold, and root alone may change the
# folder of its programs. Homebrew on an Intel Mac lets a group change it.
check_machine() {
	name=$(uname -n)
	name=${name%.local}
	case $name in
	"" | -* | *- | *[!A-Za-z0-9-]*)
		fail "this machine's name, $name, must be only letters, digits and hyphens, with no dots: rename it, then run the installer again"
		;;
	esac
	open=$(find /usr /usr/local "$bin_dir" -prune \( -perm -020 -o -perm -002 \) 2>/dev/null | tr '\n' ' ')
	[ -z "$open" ] || fail "accounts other than root's can change the folder Homestead's programs go in: run sudo chmod go-w $open, then the installer again"
}

# check_service refuses a machine whose service runs a homestead elsewhere:
# the first word of its command line.
check_service() {
	[ -f "$unit" ] || return 0
	case $os in
	Linux) runs=$(sed -n 's/^ExecStart=\([^ ]*\) .*/\1/p' "$unit") ;;
	Darwin) runs=$(plutil -extract ProgramArguments.0 raw -o - "$unit") ;;
	esac
	[ "$runs" = "$bin" ] || fail "Homestead's service runs $runs, not $bin, which the installer installs: run sudo $runs uninstall, then the installer again"
}

# sha256 prints the SHA-256 of the file $1, in hex.
sha256() {
	case $os in
	Linux) sha256sum "$1" ;;
	Darwin) shasum -a 256 "$1" ;;
	esac | cut -d ' ' -f 1
}

# download puts the release's programs for this machine in $tmp.
download() {
	archive=homestead-$system.tar.gz
	say "Downloading Homestead $release for $system..."
	curl -fsSL -o "$tmp/SHA256SUMS" "$release_url/SHA256SUMS" || fail "could not download $release_url/SHA256SUMS"
	want=$(awk -v name="$archive" '$2 == name { print $1 }' "$tmp/SHA256SUMS")
	[ -n "$want" ] || fail "$release_url/SHA256SUMS lists no $archive"
	curl -fsSL -o "$tmp/$archive" "$release_url/$archive" || fail "could not download $release_url/$archive"
	got=$(sha256 "$tmp/$archive")
	[ "$got" = "$want" ] || fail "the download of $archive is damaged: its SHA-256 is $got, and the release's SHA256SUMS says $want"
	# shellcheck disable=SC2086 # programs is a list of words
	tar -xzf "$tmp/$archive" -C "$tmp" $programs
}

# confirm asks the person at the terminal to go on, when there is one.
# Under curl | sh, standard input is the installer itself, so it reads the
# terminal.
confirm() {
	if (: </dev/tty) 2>/dev/null; then
		printf 'Press RETURN to go on, or Ctrl-C to stop. '
		read -r _ </dev/tty
	fi
}

# install_programs has the new homestead put the programs in $bin_dir, and
# install the service. It does so itself because an update of the daemon's own
# may run at the same moment, and both must then keep to one order. It runs from
# a folder in $bin_dir, which only root can open, as a system may let no program
# run in /var/tmp; and it removes that folder.
install_programs() {
	[ -d "$bin_dir" ] || as_root mkdir -p "$bin_dir"
	new=$(as_root mktemp -d "$bin_dir/.homestead.XXXXXX")
	for program in $programs; do
		as_root install -o root -g "$group" -m 0755 "$tmp/$program" "$new/$program"
	done
	as_root "$new/homestead" install --put
	new=
}

# clean_up removes what the installer wrote beside what it installs: the
# download, and $new, if the new homestead didn't take the programs from it.
clean_up() {
	rm -rf "$tmp"
	if [ -n "$new" ] && as_root test -d "$new"; then
		for program in $programs; do
			as_root rm -f "$new/$program"
		done
		as_root rmdir "$new"
	fi
}

# wait_for_daemon waits for the daemon to answer on its local socket, as it
# does a moment after its service starts: for up to 30 seconds.
wait_for_daemon() {
	tries=1
	while ! as_root "$bin" status >/dev/null 2>&1; do
		[ "$tries" -lt 30 ] || fail "the daemon gave no answer for 30 seconds: its log says why ($log)"
		tries=$((tries + 1))
		sleep 1
	done
}

# cluster_step says what enter_cluster does.
cluster_step() {
	if ! $join; then
		say "start a new cluster"
	elif [ -n "$address" ]; then
		say "join the cluster of the member at $address"
	else
		say "join the cluster on this network"
	fi
}

# enter_cluster puts this machine, which is in no cluster, in one, once it
# has what containers need: a new cluster's first machine must have Podman.
enter_cluster() {
	as_root "$bin" fix --yes </dev/null || fail "Homestead is installed, but this machine lacks what is named above: set that right, then run the installer again"
	if ! $join; then
		as_root "$bin" init
		say "Open https://$name.local:7443 now, and set a password there: until then, anyone on this network can manage the cluster."
	elif [ -n "$address" ]; then
		as_root "$bin" join "$address"
	else
		as_root "$bin" join
	fi
}

main() {
	parse "$@"
	[ -n "$release_url" ] || fail "this is the installer's source, which names no release: run a release's installer, or build Homestead as README.md says"
	release=${release_url##*/}
	platform
	if [ "$(id -u)" -ne 0 ] && ! command -v sudo >/dev/null 2>&1; then
		fail "run the installer as root, or install sudo"
	fi
	check_machine
	check_service

	# Not in /tmp, which many systems keep in memory.
	tmp=$(mktemp -d /var/tmp/homestead.XXXXXX)
	new=
	trap clean_up EXIT
	trap 'exit 1' HUP INT TERM
	download

	say "The installer will:"
	say "  - put Homestead $release in $bin_dir;"
	say "  - run it as a system service, or restart the service that runs now;"
	say "  - then, if this machine is in no cluster, install Podman if it is missing, and $(cluster_step)."
	confirm

	install_programs
	wait_for_daemon

	state=$(as_root "$bin" status | head -n 1)
	case $state in
	"This node: "*", a MEMBER")
		say "This machine runs Homestead $release, and is in a cluster. Update the cluster's other machines too, with the same command: machines on different releases may not understand each other."
		;;
	"This node is UNINITIALIZED"*) enter_cluster ;;
	*) fail "this machine is not ready to enter a cluster: $state" ;;
	esac
}

main "$@"
