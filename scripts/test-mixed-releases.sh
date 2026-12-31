#!/usr/bin/env bash
# Runs the oldest release that this build shares a cluster with, v0.1.0, and
# this build in one cluster, as three real daemons on this machine, and
# updates the cluster machine by machine (docs/compatibility.md):
#   - this build joins a cluster of two v0.1.0 nodes, and a container added
#     at each reaches the others, while this build leads and while v0.1.0
#     does;
#   - each v0.1.0 node goes over to this build on the data it has, and the
#     cluster's data level then rises to this build's;
#   - from there, a new v0.1.0 machine is refused as it joins, and one that
#     comes back on v0.1.0, with the store it had, is neither followed nor
#     read from, until it is updated.
#
# usage: scripts/test-mixed-releases.sh [PROGRAM]
#
# PROGRAM is this build for Linux and this machine's CPU, amd64 or arm64; the
# script builds it with Go if it is not given. It needs no root and no Podman:
# it runs no container. It touches nothing but a temporary folder of its own,
# which holds each daemon's data, home, and run folders. The daemons listen on
# loopback alone, on ports of their own, so they announce nothing on the local
# network, and join nothing but each other. It stops only the processes it
# started. It takes about six minutes, most of it waiting: a node leads only
# after 60 seconds, and a leader looks at the levels every 60.
set -euo pipefail

readonly old_release=v0.1.0
readonly release_url=https://github.com/szatmary/homestead/releases/download/$old_release

[ "$(uname -s)" = Linux ] || { echo "$0: needs Linux" >&2; exit 2; }
case "$(uname -m)" in
x86_64) arch=amd64 sha256=93ea123175014de2c51b76d0251faed5542a732716038ca2a323ebf16c745b69 ;;
aarch64) arch=arm64 sha256=9ca99d19d0d7cd7ab32e188efae4d3e736133aec9df9e2533c341436dbe5f441 ;;
*) echo "$0: needs amd64 or arm64" >&2; exit 2 ;;
esac
readonly arch sha256
repo=$(cd "$(dirname "$0")/.." && pwd)
readonly repo

# A short path: each data folder holds a Unix socket, whose path the system
# limits to about 100 bytes.
work=$(mktemp -d /tmp/hs-mixed.XXXXXX)
readonly work
passed=

# The nodes: a and b start on the old release, n is on this build, and late is
# a machine that asks to join at the end. pid is empty while a node is off.
declare -A port=([a]=17461 [b]=17462 [n]=17463 [late]=17464)
declare -A program=([a]=old [b]=old [n]=new [late]=old)
declare -A pid=([a]='' [b]='' [n]='' [late]='')
declare -A id=()

# finish stops the daemons still running, and removes the folder. After a
# failure it prints the end of each daemon's log, and what its join printed,
# first.
finish() {
  local node
  if [ -z "$passed" ]; then
    for node in "${!pid[@]}"; do
      [ -f "$work/$node.log" ] || continue
      echo "--- the end of $node's log" >&2
      tail -n 60 "$work/$node.log" >&2
      [ -f "$work/$node.join" ] || continue
      echo "--- what $node's join printed" >&2
      cat "$work/$node.join" >&2
    done
  fi
  for node in "${!pid[@]}"; do
    [ -z "${pid[$node]}" ] || kill "${pid[$node]}" 2>/dev/null || true
  done
  wait || true
  rm -rf "$work"
}
trap finish EXIT

say() { echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

# environment NODE sets env to NODE's environment: its own home and run
# folders, a session bus that isn't there, so that nothing reaches this
# account's systemd, and the stand-in Podman first on the path.
environment() {
  local home=$work/$1/home
  env=(PATH="$work/bin:/usr/bin:/bin" HOME="$home" XDG_CONFIG_HOME="$home/.config"
    XDG_RUNTIME_DIR="$home/run" DBUS_SESSION_BUS_ADDRESS="unix:path=$home/run/no-bus")
}

# hs NODE ARGUMENTS... is the command-line tool, of NODE's release, logged in
# to NODE.
hs() {
  local node=$1 env
  shift
  environment "$node"
  env -i "${env[@]}" "$work/${program[$node]}/homestead" "$@"
}

# prioritize NODE OTHER PRIORITY has the cluster, at NODE, rank OTHER. Such a
# change may move the lead at once, and the node that leads from then on refuses
# writes until it has heard of the change: it names the one that led, and has
# written nothing. That answer alone is tried again. Any other error ends the
# run.
prioritize() {
  local end=$((SECONDS + 30)) said
  until said=$(hs "$1" node set "${id[$2]}" --priority "$3" 2>&1); do
    [[ $said == *"daemon: this node is not leader: node "*" leads" ]] || fail "$2's priority was not set: $said"
    [ "$SECONDS" -lt "$end" ] || fail "no node took $2's priority: $said"
    sleep 1
  done
}

# on NODE COMMAND... is one of the tool's local commands, on NODE's daemon.
on() {
  local node=$1
  shift
  hs "$node" "$@" --data-dir "$work/$node/data"
}

# within SECONDS WHAT COMMAND... waits until COMMAND succeeds, and fails the
# run, naming WHAT, if it hasn't in SECONDS.
within() {
  local end=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$end" ] || fail "$what"
    sleep 1
  done
}

# start starts NODE's daemon, and waits until it answers.
start() {
  local node=$1 env
  mkdir -p "$work/$node/home/.config" "$work/$node/home/run" "$work/$node/data"
  chmod 700 "$work/$node/home/run" "$work/$node/data"
  environment "$node"
  env -i "${env[@]}" "$work/${program[$node]}/homestead" daemon --data-dir "$work/$node/data" --listen "127.0.0.1:${port[$node]}" 2>>"$work/$node.log" &
  pid[$node]=$!
  within 30 "$node's daemon did not start" on "$node" status
}

# stop stops NODE's daemon, which must end well.
stop() {
  local node=$1
  kill "${pid[$node]}"
  wait "${pid[$node]}" || fail "$node's daemon ended with an error"
  pid[$node]=
}

# goes_to NODE old|new stops NODE, if it runs, and starts it on that release,
# with the data it has.
goes_to() {
  [ -z "${pid[$1]}" ] || stop "$1"
  program[$1]=$2
  start "$1"
}

# login NODE logs the tool in to NODE, once its port answers: a node opens it
# just after its init or join has ended. The cluster has no password.
login() { within 30 "$1's port takes no login" log_in "$1"; }

# log_in NODE is one try of login.
log_in() {
  local fingerprint
  fingerprint=$(on "$1" status | sed -n 's/^Cluster CA fingerprint: //p')
  hs "$1" login "https://127.0.0.1:${port[$1]}" --ca-fingerprint "$fingerprint" >/dev/null
}

own_id() { on "$1" status | sed -n 's/^This node: .*(\([0-9a-f-]*\)), a MEMBER$/\1/p'; }

# follows LEADER NODE... succeeds if each NODE takes LEADER for the leader.
follows() {
  local leader=$1 node status
  shift
  for node in "$@"; do
    status=$(on "$node" status)
    grep -q "^Leader: .*(${id[$leader]})\$" <<<"$status" || return 1
  done
}

# pending NODE prints the ID of the node that waits for approval, as NODE
# lists it.
pending() {
  local found
  found=$(hs "$1" nodes | awk '$3 == "pending" { print $2 }')
  [ -n "$found" ] && echo "$found"
}

# joins NODE THROUGH PRIORITY has NODE join the cluster through THROUGH, where
# it is approved.
joins() {
  local node=$1 through=$2 joining
  start "$node"
  on "$node" join "127.0.0.1:${port[$through]}" >"$work/$node.join" 2>&1 &
  joining=$!
  within 30 "$node's join did not reach the cluster" pending "$through"
  hs "$through" node approve "$(pending "$through")" --priority "$3"
  wait "$joining" || fail "$node did not join"
  id[$node]=$(own_id "$node")
  login "$node"
  hs "$through" node set "${id[$node]}" --name "node-$node"
}

# holds NODE CONTAINER... succeeds if NODE's store holds each CONTAINER.
holds() {
  local node=$1 listed name
  shift
  listed=$(hs "$node" workload list)
  for name in "$@"; do
    grep -q "^$name\\b" <<<"$listed" || return 1
  done
}

# add NODE CONTAINER adds a container at NODE, which passes the write to the
# leader. No machine has its image, and no registry: it never runs.
add() {
  printf '[Homestead]\nCopies=1\n\n[Container]\nImage=registry.invalid/%s:1\n' "$2" >"$work/$2.container"
  hs "$1" workload add "$work/$2.container"
}

# logged NODE WORDS... succeeds if one line of NODE's log holds every one of
# WORDS.
logged() {
  local lines word
  lines=$(cat "$work/$1.log")
  shift
  for word in "$@"; do
    lines=$(grep -F -- "$word" <<<"$lines") || return 1
  done
}

# either_logged NODE NODE WORDS... is logged, of either NODE.
either_logged() {
  local one=$1 other=$2
  shift 2
  logged "$one" "$@" || logged "$other" "$@"
}

# refused_records NODE prints each refusal of records in NODE's log, and
# fails if there is none: a batch or a digest that holds a kind, a setting or a
# value that the build refuses. $old_release words it so, and so does this
# build:
#   - of what a merge or the leader's stream brings, the node that refuses it
#     logs "the peer's records: ", "the leader's records: " or "the peer's
#     digest: ", and why;
#   - of what it is sent, it answers invalid_argument, and the node that sent
#     it logs that.
# A merge fails for other reasons too, as a peer that doesn't listen yet, which
# are no refusal. Nor is it one if the batch was good, and applying it failed:
# the reason then begins with "apply" or "store".
refused_records() {
  grep -E "msg=\"(merge with peer|following the leader) failed\" .* err=\"replication: [^:]*: ((the (peer|leader)'s records|the peer's digest): |(push records: )?invalid_argument: replication: )" "$work/$1.log" |
    grep -E -v "'s records: (apply|store)"
}

say "get $old_release, and this build"
mkdir "$work/bin" "$work/old" "$work/new"
curl -fsSL --retry 3 -o "$work/old.tar.gz" "$release_url/homestead-linux-$arch.tar.gz"
echo "$sha256  $work/old.tar.gz" | sha256sum --check --quiet
tar -xzf "$work/old.tar.gz" -C "$work/old" homestead
if [ $# -gt 0 ]; then
  cp "$1" "$work/new/homestead"
else
  (cd "$repo" && CGO_ENABLED=0 go build -o "$work/new/homestead" ./cmd/homestead)
fi
# A node that stores the CA needs Podman's version to be one it knows. Nothing
# else here needs Podman, so nothing else works.
cat >"$work/bin/podman" <<'EOF'
#!/bin/sh
[ "$1" = --version ] && echo "podman version 5.4.2" && exit
echo "no Podman in this test" >&2
exit 125
EOF
chmod +x "$work/bin/podman"

say "two nodes on $old_release make a cluster, and this build joins it"
start a
on a init
id[a]=$(own_id a)
login a
# Off the default ports, which a node on this machine may have.
hs a setting set --git-port 17465 --services-port 17466 --registry-port 17467
hs a node set "${id[a]}" --name node-a
joins b a normal
joins n a normal

say "this build leads, and a container added at each node reaches all"
prioritize a a avoid
prioritize a n prefer
within 120 "this build does not lead" follows n a b n
add a app1
add b app2
add n app3
for node in a b n; do within 30 "$node lacks a container" holds "$node" app1 app2 app3; done

say "$old_release leads, and writes still work"
prioritize n b prefer
prioritize n n normal
within 120 "$old_release does not lead" follows b a b n
add a app4
add b app5
add n app6
for node in a b n; do within 30 "$node lacks a container" holds "$node" app1 app2 app3 app4 app5 app6; done
for node in a b n; do
  if refusal=$(refused_records "$node"); then fail "records were refused, as $node logs: $refusal"; fi
done

say "the first node on $old_release is updated"
goes_to b new
within 180 "no leader took in that b is updated" either_logged b n "a member reports another release" "node=${id[b]}" "level=1"
for node in b n; do
  if logged "$node" "raised the cluster's data level"; then fail "the level rose with a on $old_release"; fi
done

# b is switched off here, with the store it has, for later.
say "the last one is updated while the other is off, and the level rises"
stop b
within 60 "this build does not lead" follows n a n
goes_to a new
within 180 "the level did not rise" logged n "raised the cluster's data level" "level=1"
add a app7
for node in a n; do within 30 "$node lacks a container" holds "$node" app1 app2 app3 app4 app5 app6 app7; done

say "a new machine on $old_release is refused"
start late
if on late join "127.0.0.1:${port[n]}" >"$work/late.join" 2>&1; then fail "a machine on $old_release joined"; fi
grep -q 'update this machine first' "$work/late.join" || fail "the refused machine was not told to update"
stop late

say "the node that was off comes back on $old_release, alone, and leads itself"
stop a
stop n
goes_to b old
within 120 "$old_release does not lead alone, so what follows would show nothing" follows b b
add b stray

say "the updated nodes don't follow it, nor take what it wrote"
start a
start n
within 150 "the updated nodes have no leader of their own" follows n a n
within 60 "the node on $old_release was not told to update" logged b "update this machine first"
add a app8
for node in a n; do within 30 "$node lacks a container" holds "$node" app8; done
sleep 20 # ten heartbeats: time for either side to follow the other
follows n a n || fail "an updated node follows the one on $old_release"
for node in a n; do
  if holds "$node" stray; then fail "$node took a record of the node on $old_release"; fi
done
if holds b app8; then fail "the node on $old_release took a record of the cluster's"; fi

say "it is updated, and is a member as before"
goes_to b new
within 180 "the nodes don't agree on a leader" follows b a b n
for node in a b n; do
  within 60 "$node lacks a container" holds "$node" app1 app2 app3 app4 app5 app6 app7 app8 stray
done

passed=yes
say "passed"
