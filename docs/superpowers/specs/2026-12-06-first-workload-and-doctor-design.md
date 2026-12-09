# First workload and the Doctor: design

Status: draft for the owner's approval, 2026-12-06.
Parent: `2026-12-02-homestead-architecture-design.md` (section 11,
Workloads). Builds on the finished cluster core
(`2026-12-02-cluster-core-design.md`).

## 1. Intent

The cluster core runs on the test cluster: seven nodes that find each other,
elect a leader, replicate the store and show themselves on the page. Nothing
runs on them yet. This is the first slice of Workloads, and it does two
things the owner asked for (2026-12-06):

- **A hello world that runs on each machine.** It is an ordinary Podman
  quadlet file, added once with the command-line tool. The owner chose its
  placement: *one copy on every node with Podman*.
- **A Doctor tab.** It tells the user when software Homestead needs, such as
  Podman, is missing from a node, and what to do about it.

The two meet at one point. A node without Podman cannot run the hello world,
and the page says so and points to the Doctor. Installing Podman there makes
the Doctor turn green and the hello world start on that node within a
minute, with nothing else to do.

The project's goal is ease of management, not high availability. Every
choice below prefers the simple, predictable behaviour.

## 2. Goals

1. Each node checks for the software workloads need and reports the result.
   A *Doctor* tab lists every node's checks, each failure with a one-line
   fix. The Overview shows how many problems there are.
2. A workload kind, *quadlet*, whose definition is stored in the cluster
   store. `homestead workload add FILE` adds or replaces one,
   `homestead workload remove NAME` removes it, and
   `homestead workload list` lists them with their state on each node.
3. One placement, *every node*: each node that can run the workload runs one
   copy of it. The leader assigns nothing.
4. On each node, the daemon writes the quadlet into the system quadlet
   directory, has systemd load it, starts it, keeps it running, and reports
   its state.
5. A *Workloads* tab shows each workload's state on every node.
6. `examples/hello.container`: a tiny web server that answers
   `hello from <the node's hostname>`, on amd64 and arm64 alike.

## 3. Non-goals (later slices of Workloads)

- Other placements: one copy, allowed nodes, the per-node "run nothing here
  unless named" setting, architecture as a placement rule. These come with
  the scheduler.
- Secrets, volumes, health checks, failover settings, the web proxy,
  workload names, shells inside containers, logs on the page.
- The Podman REST API. This slice reads state from systemd (see 5.4).
- Docker. The owner wants it later, because Homestead is for other people
  and some prefer Docker. Podman comes first (owner, 2026-12-09). The
  Doctor's checks are therefore written for Podman alone.
- Each container's CPU and memory use. Monitoring in this slice is each
  node's state for each workload.
- The macOS backend and the *application* kind.
- Quadlet types other than `.container` (`.pod`, `.volume`, `.network`,
  `.kube`, `.image`, `.build`).
- Adding, editing or removing workloads on the page. The page only shows
  them; the full web UI (project 5) edits them.
- Checks for software that nothing uses yet.

## 4. Anti-goals

- **Homestead never touches a file it did not write.** A node may already
  run its own quadlets: one of the test cluster's nodes keeps twenty of its
  own in the system quadlet directory. Homestead reads, writes and deletes
  only files named `homestead-<name>.container` there.
- **No silent fallbacks.** A file the daemon cannot run is reported as
  failed with its reason, never skipped. A node that cannot run workloads
  says why. A definition with a setting the daemon does not know is
  refused at `add`, never run without it.
- **No machinery for failure tolerance that this slice does not need**: no
  leader assignments, no retries beyond the one rule in 6.3.

## 5. Approaches

Each choice below is **my call** unless it says otherwise. I picked the
first option in each.

### 5.1 How a node learns which workloads to run

1. **A store record that every node reads for itself (picked).** The
   definition is a record of a new kind, `workload`. Each node that holds
   the store already receives it by replication, and acts on it. A worker
   holds no store, so it receives the workload records in the member-list
   stream it already follows (6.2). The leader's only part is the write.
   This fits *every node*, which needs no decision about where to run.
2. **The leader assigns each node its workloads.** That is what one-copy
   placement and failover will need, but for *every node* it adds an RPC
   and the leader's bookkeeping with nothing to decide. It comes with the
   scheduler.

### 5.2 How the Doctor's results and workload states reach the page

1. **In the heartbeat, as live usage already does (picked).** Every node,
   workers included, sends a heartbeat every two seconds. The page sees a
   change within seconds, and a node that goes offline shows as offline
   rather than with stale results.
2. **In the node record.** A node's facts are read only once, at start, and
   only the leader writes node records. Results there would need a leader
   write on every change and would stay stale for an offline node.

### 5.3 How the daemon drives systemd

1. **systemd's D-Bus interface, through the pure-Go
   `github.com/coreos/go-systemd/v22/dbus` (picked).** This is the spec's
   recommendation (section 11). It needs no cgo, so the static builds stay as
   they are.
2. **Running `systemctl`.** The spec allows a command only where no
   interface exists, and here one does.

### 5.4 How the daemon reads a workload's state

1. **The systemd unit's state over D-Bus (picked for this slice).** The
   unit is active, activating, failed or inactive. That is enough for
   running, starting, failed and stopped.
2. **Podman's REST API** (the spec's recommendation). It needs
   `podman.socket` enabled on every node, which would be one more check. It
   is worth that once health checks need container detail, so it comes with
   them.

## 6. Design

### 6.1 The workload definition

A definition is an ordinary quadlet `.container` file plus one extra
section, `[Homestead]`, holding the cluster settings (spec section 11). The
section's name is my call. This slice knows one key:

```ini
[Homestead]
Placement=every-node
```

- `Placement` is required. The only value is `every-node`. The error for a
  missing key names that value, so the user never has to guess.
- Any other key in `[Homestead]` is refused, and the error names it.
- The workload's name is the file's base name without `.container`. It must
  be a DNS label: lowercase letters, digits and hyphens, 1 to 63
  characters, starting and ending with a letter or digit. It will become a
  workload name in the web proxy later. Any other suffix is refused.
- The file must have a `[Container]` section with an `Image=` key. Anything
  else in it is Podman's business and is passed through unchanged.
- The whole file is at most 64 KiB.
- The `[Homestead]` section is removed, and the rest is stored exactly as
  written: comments, ordering and line continuations untouched. The
  section parser must treat a line inside a continuation, one following a
  line that ends in `\`, as part of that value, never as a section header.

The leader checks all of this when `add` reaches it. `records.Check` checks
the record again, since it is the intake gate for replicated records.

### 6.2 The record and its delivery

- A new store kind, `workload`, whose id is the workload's name.
- `WorkloadRecord`, in `records.proto`, has these fields:
  - `kind`: the string `"quadlet"`. The spec treats a workload's kind as
    an open set, so the store, the API and the page handle workloads
    generically and only the node's backend knows how to run a kind.
    `Check` refuses any other kind for now.
  - `unit_type`: `"container"`.
  - `quadlet`: the file with `[Homestead]` removed.
  - `placement`: an enum whose only valid value is `EVERY_NODE`.
- `Check` enforces the rules in 6.1 that apply to a record: the name, the
  kind, the unit type, the placement, and a quadlet that is not empty and
  at most 64 KiB.
- The write is the ordinary leader write (`Core.Write` / `Core.Delete`).
  The Add and Remove RPCs are marked `Mutates`, so a non-leader forwards
  them.
- **Workers.** `MembersResponse` gains the live workload records beside the
  node records. `join.Server.Members` sends the list again whenever a node
  record or a workload record changes. A worker keeps the latest list in
  memory only. Until the stream delivers one after a restart or a reboot,
  the worker runs what its files say (6.3, step 1).
- **A worker made ranked** creates its store seeded with its latest
  workload records along with the node records. Seeded with node records
  alone, its reconciler would read an empty list and remove every workload
  until the first merge.
- Deploy the new build to every node together. An older node's
  `records.Check` refuses a kind it does not know.

### 6.3 Running workloads on a node

Each node runs one *workload reconciler*, as a task beside the others in
`runRole`, on ranked nodes and workers alike. It has three inputs:

- the list of workload records: from the store on a node that holds it,
  from the member stream on a worker;
- the node's latest Doctor results (6.4);
- the `homestead-*.container` files in `/etc/containers/systemd/`.

It runs a pass when the list changes, when the Doctor's results change,
and every 10 seconds. A pass does the following:

1. **No list yet** (a worker whose stream has not delivered one since it
   started): the node keeps running what its files say. It starts each
   `homestead-*.container` unit present, by step 4's rules, and reports
   those. It writes and removes nothing. "No list" is never treated as an
   empty list. So after a power cut a worker runs its workloads again
   without waiting for a ranked node, as the spec's "a node that cannot
   reach a leader keeps running its workloads" asks. The price: a workload
   removed while the worker was down runs until the list arrives. The files
   get no `[Install]` section; the daemon starts them, at boot as at any
   other time.
2. **The node cannot run workloads** (a Doctor check that workloads need has
   failed, or the node is not Linux): touch nothing, and report every
   workload as *blocked*, naming the reason.
3. Otherwise, **make the files match the list.**
   - For each workload, the file is `homestead-<name>.container`. Its
     content is one comment line saying Homestead wrote the file and will
     overwrite changes, then the stored quadlet.
   - A missing or different file is written atomically, by writing a
     temporary file in the same directory and renaming it, with mode 0644.
   - A `homestead-*.container` file that is not in the list is removed
     after its unit is stopped.
   - If any file changed, systemd is reloaded (D-Bus `Reload`), which runs
     Podman's quadlet generator.
4. **Start what should run.**
   - A workload whose file changed in this pass is restarted (`RestartUnit`
     on `homestead-<name>.service`, which also starts it if stopped).
   - A workload whose unit is inactive or failed is started. This happens
     at most once a minute per workload, so a container that keeps failing
     is retried slowly, not hammered.
   - This is the spec's "the cluster keeps each one running and restarts it
     if it stops". It means a unit stopped by hand with `systemctl stop`
     starts again. To stop a workload, remove it.
5. **Read and report each workload's state** from its unit's `LoadState`,
   `ActiveState` and `Result`:

   | Unit | Reported state |
   |---|---|
   | active | running |
   | activating (including the first image pull) | starting |
   | inactive | stopped (to be started by the next pass) |
   | failed | failed, with systemd's `Result`, e.g. `exit-code` |
   | not found after a reload | failed: Podman's quadlet generator made no unit from the file; the node's journal says why |
   | (step 2) | blocked: names the failing Doctor check |

   A write, D-Bus or reload error makes the affected workloads *failed*,
   with the error as the detail. It is logged at Error once until it
   changes, following the daemon's existing `failureLog` pattern.

**Leaving.** When a node leaves the cluster or finds itself removed, it
stops every Homestead unit and deletes every `homestead-*.container` file
before it wipes its data, then reloads systemd. If systemd cannot be
reached, it logs that and carries on leaving. Stopping the daemon alone
stops nothing: a node that cannot reach a leader keeps running its
workloads (spec section 11).

**Other operating systems.** Only Linux runs workloads in this slice. On
macOS the reconciler touches nothing and reports every workload as
*blocked: workloads run on Linux nodes only, for now* (step 2). The Doctor
shows the same as a note (6.4).

### 6.4 The Doctor

Each node runs its checks at start and every 60 seconds. A run that
changes a result wakes the reconciler. Each check has four parts:

- a name;
- whether it passed;
- what was found, e.g. `5.4.2` or `not installed`;
- for a failure, a one-line fix.

The checks:

| Check | Passes when | Fix when it fails |
|---|---|---|
| Podman | `podman --version` runs and reports 4.4 or later. Quadlets need 4.4. There is no other interface for the installed version, so the command is allowed. | Missing, on a Debian-family node (Debian, Ubuntu, Raspberry Pi OS: read from `/etc/os-release`): `sudo apt install podman`. Missing on Fedora: `sudo dnf install podman`. Missing elsewhere: "install Podman 4.4 or later". Too old: "quadlets need Podman 4.4 or later; this node has X". |
| systemd | the system bus answers, and systemd's manager reports its version | "workloads need systemd as the init system, reachable on the system D-Bus" |
Both block the reconciler (6.3, step 2) when they fail, and each failure
counts as one problem.

A node that is not Linux runs neither check. Its Doctor entry is one
*note*, not a problem: "workloads run on Linux nodes only, for now". The
user cannot fix it, so it never counts toward the Overview's problems.

### 6.5 Wire and API

- **`peer.proto` `Heartbeat`** gains two fields:
  - `repeated Check checks`: name, ok, found, fix;
  - `repeated WorkloadStatus workloads`: name, state, detail, for the
    workloads in the node's current list.

  They travel and are stored like `usage`. The membership table keeps each
  peer's latest heartbeat. They are not a table *change* (`OnChange`); the
  page's watch already wakes on every heartbeat interval.
- **`public.proto`**:
  - `Node` gains `repeated DoctorCheck checks`. It is empty for a node not
    heard from since the answering node started.
  - A new `WorkloadsService` has four RPCs:

    | RPC | Does | Policy |
    |---|---|---|
    | `Add(file_name, content)` | answers whether it added or replaced | `AccessWrite`, `Mutates` |
    | `Remove(name)` | removes it | `AccessWrite`, `Mutates` |
    | `List()` | returns a `WorkloadsView` | `AccessRead` |
    | `Watch()` | streams `WorkloadsView` | `AccessRead` |

  - While the cluster is open (no admin password set), `Add` and `Remove`
    are allowed with no credential, like every other call but token
    creation (owner, 2026-12-06). The cost is accepted: until a password is
    set, anyone on the home network can run any container, a privileged
    one included, as root on every node with Podman. The write scope is the
    spec's: "change workloads, volumes, secrets, and node settings".
  - `WorkloadsView` lists each workload's name, placement and stored
    quadlet. For every APPROVED node it gives the node's id and name, its
    state, and the detail.
  - A node gets the state *no report* when the answering node has no
    heartbeat from it that mentions the workload, and *offline* when it is
    not connected.
  - The view wakes on a `workload` record change, as `NodesService.Watch`
    wakes on its kinds, and on the membership interval.
  - A worker forwards every public call, reads included, as it does today
    (cluster-core spec section 15). It holds no store, so it cannot check a
    caller's credentials. So the API reads the workload list only from the
    store. The member stream's list feeds only a worker's reconciler.

### 6.6 Command-line tool

These follow the `secret set` pattern in `internal/cli`.

- `homestead workload add FILE` reads the file and sends its base name and
  content. It prints one line: `Added workload hello: one copy on every
  node with Podman.` or `Replaced workload hello.`
- `homestead workload remove NAME` removes the workload.
- `homestead workload list` prints one row per workload: its name, its
  placement, and a summary such as `running on 6 of 7 nodes; node-5:
  blocked (Podman not installed)`.

### 6.7 The page

- The nav becomes: Overview, Nodes, Workloads, Doctor, Settings. Each new
  tab is a route (`#/workloads`, `#/doctor`) in `route.ts`, with a render
  branch in `Frame.svelte`.
- **Doctor tab.** Nodes with a failed check come first. Each node lists its
  checks with a pass or fail mark and what was found; each failure shows
  its fix as copyable text. A disconnected node shows "offline", and its
  last results are not shown.
- **Overview.** It gains one line linking to the Doctor: `Doctor: all
  checks pass`, or `Doctor: 1 problem on 1 node`. Offline nodes are not
  counted; the Overview already shows them.
- **Workloads tab.** It is read-only. For each workload: its name, its
  placement in words, and one row per node with the state in plain words.
  A blocked node's row reads "can't run here: Podman not installed" and
  links to the Doctor. The stored quadlet can be expanded to view.

```
Workloads
  hello · one copy on every node with Podman
    node-1   running
    node-2   running
    node-5   can't run here: Podman not installed  → Doctor
    node-6   starting
```

### 6.8 The hello world

`examples/hello.container`:

```ini
# Homestead's hello world: one copy on every node with Podman.
# Add it with:  homestead workload add examples/hello.container
# Then open http://<node>.local:8088/ on any node running it.

[Homestead]
Placement=every-node

[Unit]
Description=Homestead hello world

[Container]
Image=docker.io/library/busybox:1.37
Network=host
Exec=sh -c "echo hello from %H > /tmp/index.html && exec httpd -f -p 8088 -h /tmp"
```

- busybox is a multi-arch image, so the same file runs on arm64 and amd64.
- `Network=host` makes the server listen on the node's own port 8088, with
  no bridge or port forwarding. A node whose firewall rules were changed by
  other software (Docker sets forwarding to drop) still serves it. This
  slice is not meant to test container networking. Port 8088 is free on
  all seven test nodes.
- `%H` is systemd's hostname specifier. It is expanded when the unit
  starts, so the file names no machine.

## 7. Spec amendments

These go in the same commit as this design.

- **Architecture spec, section 16.**
  - Trusted HTTPS moves from "fast follow after the core" to the last
    project, after the full web UI (owner, 2026-12-06).
  - The owner then began Workloads, ahead of remote access, with this
    slice.
  - The same change goes in the summary-of-decisions line that calls it a
    fast follow, and in the cluster-core spec's out-of-scope line.
- **Architecture spec, section 11.**
  - The cluster section is named `[Homestead]` (6.1).
  - *Every node* is the first placement built (owner, 2026-12-06).
  - This slice reads state from systemd. The Podman REST API comes with
    health checks.

## 8. Verification

**Unit tests**, on the Mac and on the boards:

- definition parsing: the section is stripped while continuations and
  comments survive, and every refusal in 6.1 is tested;
- `records.Check` for the new kind;
- the reconciler against a fake systemd and a temporary directory, covering:
  - no list yet;
  - blocked;
  - write, replace and remove;
  - a foreign file left alone;
  - the once-a-minute start limit;
  - the state mapping;
- parsing Podman's version, and choosing the fix from `/etc/os-release`;
- heartbeat encode and decode;
- both views;
- the CLI commands;
- the page's routes.

**On the test cluster.** I run all of this myself:

1. Deploy one build to all seven nodes.
2. The Doctor tab shows the six nodes with Podman passing, and the board
   without Podman failing its Podman check with the `apt` fix. The Overview
   shows 1 problem. (Screenshots.)
3. Before adding anything, record a listing and checksums of the system
   quadlet directory on every node.
4. Run `homestead workload add examples/hello.container`. Within about 30
   seconds the Workloads tab shows *running* on six nodes and *can't run
   here* on the seventh. On each of the six, `curl
   http://<node>.local:8088/` answers `hello from <hostname>`.
5. Run `systemctl stop homestead-hello` on one board. It runs again within
   about 10 seconds.
6. Install Podman on the seventh board. Within about a minute its Doctor
   check passes and hello runs there.
7. Have a board leave the cluster. Its `homestead-hello.container` is gone
   and the unit stopped. Rejoin it, and hello runs there again.
8. Run `homestead workload remove hello`. Every `homestead-*` file is gone
   and the units are stopped. Every other file in every node's quadlet
   directory is byte-for-byte as recorded in step 3.

## 9. Left to the builder

- Package layout. A suggestion: `internal/doctor` for the checks;
  `internal/workload` for parsing and the reconciler; a thin systemd
  adapter behind an interface the reconciler's tests fake.
- Proto field numbers and message names beyond those named here.
- Exact wording on the page and in the CLI, within the meanings above.
- How the reconciler reads its list on a worker versus a ranked node: one
  small interface over both sources.
