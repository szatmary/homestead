# Compatibility between releases

For contributors. A cluster is updated one machine at a time, so for a while
it holds two releases, and a machine that is off may come back on the older
one weeks later. This page says what a change must keep to for that to work.

## The rule

Nothing that an older member would refuse is written, sent, or named in a
digest, until every member can read it.

Records travel in batches, and a batch is taken whole or not at all. A build
refuses a batch that holds a kind of record it doesn't know, a setting it
doesn't know, or a value its rules refuse. So one such record stops the older
machine from taking any record, and it can no longer lead.

## The data level

- `records.DataLevel` is the highest data level a build understands. v0.1.0 and
  v0.1.1 are at 0.
- Each node reports its build's level in its heartbeats, and as it asks to
  join. The leader writes it to the node's record.
- Each node also reports the cluster's level as it knows it, so a member that
  was off as the level rose learns it from the first updated member it hears.
- The cluster's level is the lowest among the approved members, as each last
  reported it, those switched off included. The leader raises it by itself, in
  the setting `data-level`. It never goes down.
- A record whose kind needs a higher level is refused as it is written, saying
  "update node-a first", and is left out of every digest and batch.
- A machine that is off for good holds new features back until it is updated or
  removed. The Doctor names it, on the leader.

Once the level is raised, a build below it:

- can't join: "update this machine first";
- doesn't start on data of a higher level;
- if it comes back with an older store, as from a backup, is not followed, and
  no record is taken from it or sent to it, until it is updated. It may lead
  itself meanwhile. What it wrote then merges once it is updated, as after a
  network split: of two changes to one record, the later stays;
- if it holds a store, counts as not connected: no container is placed on it,
  and what it had moves after five minutes, as after a network split. A worker
  on v0.1.0 or v0.1.1 still follows the member list, and keeps its containers.

A node that starts can't tell at first whether an older machine it hears is a
member still to be updated, or one that came back. So for its first 10
seconds it follows no machine below its own build's level, and exchanges no
records with one.

One case remains. A node missed the raise, because it was off or cut off from
the network, and then hears a machine that came back on the older release
before any member that knows the new level. It treats that machine as a member
until it hears one that does. A node that was off does so only once its first
10 seconds are over. An updated member that missed the raise too doesn't help
it. Once the node is told the level it stops, but a store may have taken what
the older machine wrote, as it does anyway once that machine is updated.

A machine on the current release that asks to join while v0.1.0 or v0.1.1
leads is recorded at level 0. If the level rises before you approve it, reject it, and
have it join again.

## To add what an older release would refuse

This is a new kind of record, a new setting, or a value that an older build's
rules refuse, such as a new value of an enum that its `records.Check` checks.

1. Raise `records.DataLevel` by one, once per release at most.
2. For a new kind, add it with that level to `kindLevels` in
   `internal/records/level.go`. Writes and replication then hold it back.
3. For a new setting, or a new value in a kind there already is, call
   `records.CheckLevel` where it is written, before the write.
4. Test it at the level below: the write is refused, and names the machines to
   update.

A member list, which workers follow, has fields of its own: send a new kind in
a new field.

A worker whose build knows levels refuses the member list of a cluster above
its own, so it doesn't see what is assigned to it. The leader still counts it
as connected, which is right for v0.1.0 and v0.1.1 alone. A release that raises the level
to 2 must count such a worker as not connected (`membership.Peer.OutOfStep`).

## What is safe without it

- A new field in a record, a request or an answer, if the build works when it
  is absent. An older build keeps a field it doesn't know when it writes the
  record again. The exception is the record of a removed node, which it refuses
  if it holds a field beyond those that removal keeps.
- A new call, if its caller takes "unimplemented" for an answer.
- A call that asks for more than an older release does, if its caller first
  checks the cluster's level, and the level of the machine it calls. A build
  for another CPU type does so (`records.CrossBuildLevel`).
- Anything a node keeps to itself.

Never reuse or renumber a field, or change its type or its meaning.

## The updater's command line

As a node updates itself, the `homestead-fix` that is installed runs the new
release's `homestead install --put --not-older-than VERSION`, from a folder in
`/usr/local/bin`. So every later release must take those flags, and mean the
same by them.

## The record of an update

While a cluster is updated, one record holds how far the update is
(`UpdateRecord`), and leaders of both releases read it and write it: the leader
is updated last, and the next one, on the new release, finishes. A machine that
was off is updated weeks later by a leader of the new release. So in
`UpdateRecord` and `NodeUpdate`:

- Add only fields that work when they are absent. An older leader keeps them,
  but doesn't set them.
- A new state is a value that an older build refuses, and needs a higher data
  level. The level rises only once every machine is updated, so no update to
  the release that adds one can use it.

The same holds for `PeerService.InstallRelease`, which a leader calls on
machines of the older release: a request that an older machine takes for
another, or an answer that means something else, breaks the update to the
release that changes it.

## What CI checks

- `make breaking` compares `proto/` with the tag that
  `records.OldestRelease` names.
- `scripts/test-mixed-releases.sh` runs that release and this build in one
  cluster of real daemons, and updates it machine by machine.

The oldest release stays until a release says that it no longer takes updates
from it.
