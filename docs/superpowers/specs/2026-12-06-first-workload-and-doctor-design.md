# Containers on the page, and the Doctor: design

Status: draft for the owner's approval. Begun 2026-12-06, revised 2026-12-09.
Parent: `2026-12-02-homestead-architecture-design.md` (section 11,
Workloads). Builds on the finished cluster core
(`2026-12-02-cluster-core-design.md`).

## 1. Intent

The cluster core runs on the test cluster: seven nodes that find each other,
elect a leader, replicate the store and show themselves on the page. Nothing
runs on them yet. This is the first slice of Workloads. It covers running
and monitoring containers with Podman, and creating them on the page.

What the owner asked for:

- **A hello world that runs on each machine** (2026-12-06). Its placement is
  the owner's choice: *one copy on every node with Podman*.
- **A Doctor tab** that tells the user when software Homestead needs, such as
  Podman, is missing from a node, and what to do about it (2026-12-06).
- **Containers on the page, and how to create them** (2026-12-09). The
  owner's choices:
  - a form and the file side by side, kept in step;
  - an API that does everything the page does;
  - the file as the stored form, with the server converting between form
    and file;
  - a list with one row per container;
  - a container page showing time up, restart count and Open links.
- **Podman now, Docker later** (2026-12-09). Homestead is for other people's
  clusters too, and some prefer Docker. This slice builds Podman only, but
  must not make Docker hard to add.

A node without Podman cannot run containers. The page says so and points
to the Doctor. Installing Podman there makes the Doctor turn green and the
node's containers start within a minute, with nothing else to do.

The project's goal is ease of management, not high availability. Every
choice below prefers the simple, predictable behaviour.

## 2. Goals

1. **The Doctor.** Each node checks for the software containers need and
   reports the result. A Doctor tab lists every node's checks, each failure
   with a one-line fix, and the Overview counts the problems.
2. **Containers are stored in the cluster store.** Each one is a quadlet
   `.container` file plus a `[Homestead]` section.
3. **Every node runs them.** The only placement is *every node*: each node
   that can run the container runs one copy. On each node the daemon writes
   the quadlet into the system quadlet directory, has systemd load it,
   starts it, keeps it running, and reports its state, time up and
   restarts.
4. **A public API** that creates, updates and removes containers from either
   form fields or a file, converts between the two, and lists and watches
   containers with their state on every node.
5. **The page.**
   - A Workloads tab with one row per container.
   - Each container's own page.
   - A New/Edit container editor with Form and File tabs kept in step.
   - Removing a container.
6. **The command-line tool:** `homestead workload add FILE`, `remove NAME`
   and `list`.
7. **`examples/hello.container`:** a tiny web server that answers
   `hello from <the node's hostname>` on amd64 and arm64 alike.
8. **Each node's Homestead version on the page** (owner, 2026-12-09):
   which build of Homestead each node is running (section 6.11).

## 3. Non-goals (later slices)

- **Docker.** The owner wants it later. Section 6.9 says what this slice
  does so that adding Docker means adding an engine, not reshaping the rest.
- **Other placements:** one copy, allowed nodes, the per-node "run nothing
  here unless named" setting, and architecture as a placement rule. These
  come with the scheduler.
- **Other workload features:** secrets, volumes, health checks, failover
  settings, the web proxy, workload names, shells inside containers, and
  logs.
- **Each container's CPU and memory use.** Monitoring in this slice is each
  node's state for each container, its time up and its restarts.
- **The Podman REST API.** This slice reads state from systemd (see 5.4).
- **Outside this slice:** the macOS backend, the *application* kind, and
  quadlet types other than `.container` (`.pod`, `.volume`, `.network`,
  `.kube`, `.image`, `.build`).
- **Importing compose files.**
- **Checks for software that nothing uses yet.**

## 4. Anti-goals

- **Homestead never touches a file it did not write.** A node may already
  run its own quadlets: one of the test cluster's nodes keeps twenty of its
  own in the system quadlet directory. Homestead reads, writes and deletes
  only files named `homestead-<name>.container` there.
- **The form never loses what the file says.** A setting the form has no
  field for stays in the file untouched, and the form shows it.
- **No silent fallbacks.**
  - A file the daemon cannot run is reported as failed with its reason,
    never skipped.
  - A node that cannot run containers says why.
  - A definition with a `[Homestead]` setting the daemon does not know is
    refused, never run without it.
- **No failure-tolerance machinery this slice does not need:** no leader
  assignments, and no retries beyond the one rule in 6.3.

## 5. Approaches

Choices marked *owner* are the owner's. All others are **my call**, and in
each of those I picked the first option.

### 5.1 How a node learns which containers to run

1. **A store record that every node reads for itself (picked).**
   - The definition is a record of a new kind, `workload`.
   - Each node that holds the store already receives it by replication,
     and acts on it.
   - A worker holds no store, so it receives the workload records in the
     member-list stream it already follows (6.2).
   - The leader's only part is the write.

   This fits *every node*, which needs no decision about where to run.
2. **The leader assigns each node its containers.** One-copy placement and
   failover will need that. For *every node* it adds an RPC and leader
   bookkeeping with nothing to decide. It comes with the scheduler.

### 5.2 How Doctor results and container states reach the page

1. **In the heartbeat, as live usage already does (picked).** Every node,
   workers included, sends one every two seconds. A change shows within
   seconds, and an offline node shows as offline, not with stale results.
2. **In the node record.** Facts are read only at start, and only the
   leader writes node records. Results there would need a leader write on
   every change and would stay stale for an offline node.

### 5.3 How the daemon drives systemd

1. **systemd's D-Bus interface, through the pure-Go
   `github.com/coreos/go-systemd/v22/dbus` (picked).** This is the spec's
   recommendation. It needs no cgo, so the static builds stay as they are.
2. **Running `systemctl`.** The spec allows a command only where no
   interface exists, and here one does.

### 5.4 How the daemon reads a container's state

1. **The systemd unit's properties over D-Bus (picked for this slice).**
   - `ActiveState` and `Result` give running, starting, failed or
     stopped.
   - `ActiveEnterTimestamp` gives the time up.
2. **Podman's REST API** (the spec's recommendation). It needs
   `podman.socket` enabled on every node, which would be one more check. It
   is worth that once health checks need container detail, so it comes
   with them.

### 5.5 How someone creates a container on the page

1. **A form:** name, image, ports, environment. Homestead writes the file.
2. **The file in a checked text editor,** with templates.
3. **A form and the file on two tabs, kept in step (*owner*: this, plus
   the API).** A newcomer or Docker user starts with the form. A Podman
   user can still reach every setting, and existing files paste straight in.

### 5.6 What is stored, and where form and file are converted

1. **The file is stored, and the server converts (*owner*).**
   - One Go package reads a quadlet into the form's fields plus the
     settings that are only in the file.
   - It writes field changes back into the file in place.
   - The API and the page both use it, so form and file never disagree.
2. **The fields are stored, and each node generates the file.** A pasted
   file would lose its comments and layout.
3. **The page converts, and the API takes files only.** Scripts would have
   to write quadlet files, and the conversion would live where the CLI
   cannot use it.

### 5.7 The list

1. **One row per container, with each node as a dot (*owner*).**
2. **Grouped by node.** It repeats every container on every node.

## 6. Design

### 6.1 The definition

A definition is an ordinary quadlet `.container` file plus one extra
section, `[Homestead]`, holding the cluster settings (spec section 11). The
section's name is my call. This slice knows one key:

```ini
[Homestead]
Placement=every-node
```

- **`Placement`** is required, and its only value is `every-node`. The
  error for a missing key names that value. Any other key in `[Homestead]`
  is refused, and the error names it.
- **The name** comes from the file name: `hello.container` is the
  container `hello`. It must be a DNS label, because it will become a name
  in the web proxy later:
  - lowercase letters, digits and hyphens;
  - 1 to 63 characters;
  - starting and ending with a letter or digit.

  The name `new` is refused, because the page's `#/workloads/new` is the
  editor. A name never changes: renaming means removing the container and
  creating it again.
- **`[Container]`** is required, with one non-empty `Image=` key. `Image=`
  and `Exec=` may each appear once: the form models one image and one
  command, so a second one is refused, naming its line ("Image= is set
  twice"), rather than left to Podman, which would use the last. Everything
  else in the file is Podman's business and passes through unchanged.
- **Size:** the whole file is at most 64 KiB.
- **What is stored** is the file exactly as written, `[Homestead]` included:
  comments, order and line continuations untouched. The node strips
  `[Homestead]` when it writes the quadlet out (6.3).
- **Parsing** follows systemd's unit-file syntax:
  - `#` and `;` start comments;
  - a line ending in `\` continues on the next, and a line inside a
    continuation is never a section header;
  - a key may repeat, except `Image=` and `Exec=` in `[Container]` and
    `Placement=` in `[Homestead]`, which may appear once.

The leader checks all of this on every create and update. `records.Check`
checks the record again, since it is the intake gate for replicated
records.

### 6.2 The form's fields, and converting

A new package, `internal/quadlet`, is the single place that understands the
file. Its *fields* are what the form shows. Every one is something any
container engine has:

| Field | In the file | Notes |
|---|---|---|
| Name | the file name | read-only when editing |
| Image | `[Container] Image=` | required |
| Command | `[Container] Exec=` | optional; shown and edited as one line, in systemd's quoting |
| Ports | `[Container] PublishPort=` | each a host port, a container port, and TCP or UDP |
| Environment | `[Container] Environment=` | KEY=VALUE pairs; one line may hold several, in systemd's quoting |
| Runs on | `[Homestead] Placement=` | only "every node" for now |

**Only in the file.** Every other line is a setting that exists only in the
file, and the form lists these read-only. That covers:

- other `[Container]` keys, such as `Network=` or `Memory=`;
- the `[Unit]`, `[Service]` and `[Install]` sections;
- a `PublishPort=` the form cannot express, such as one with an IP address
  or a port range.

**Two operations, used by both the API and the page:**

- **Fields from a file.** It returns the fields, the settings only in the
  file, and any problems with their line numbers. A file with a problem
  has no fields: the Form tab says to fix the file first.
- **A file from fields.** It takes the fields and, when editing, the
  current file, and returns the new file.
  - Only the lines of the modelled keys change. A changed value is
    rewritten on its own line, a removed port or variable loses its line,
    and a new one is added after the last line of its key in
    `[Container]`.
  - Every other line, comments included, stays exactly as it was.
  - With no current file, it writes a new one: `[Homestead]`, then
    `[Container]` with the fields.

**Round trip.** Fields from a file, then a file from those same fields,
gives back the identical file. Tests pin this on every example and test
file.

### 6.3 The record and its delivery

- **The store kind** is `workload`, and the id is the container's name.
- **`WorkloadRecord`** (in `records.proto`) has three fields:
  - `kind`: `"container"`. The spec treats a workload's kind as an open
    set: the store, the API and the page handle workloads generically, and
    only the node's engine knows how to run a kind. The spec's two kinds
    are *quadlet* and *application*. Naming this one `container` rather
    than `quadlet` is my call: it is a container whatever the engine, and
    the quadlet is how it is written down (see 6.9). `Check` refuses any
    other kind for now.
  - `file`: the whole definition, `[Homestead]` included.
  - `placement`: an enum whose only valid value is `EVERY_NODE`. It is
    parsed from the file and stored beside it so that nothing has to parse
    the file again just to place it.
- **`Check`** enforces 6.1 again on every record: the name, the kind, the
  placement, and the file's syntax, size, required keys, and agreement
  with `placement`.
- **Writes** go through the ordinary leader write (`Core.Write` and
  `Core.Delete`). Create, Update and Remove are marked `Mutates`, so a
  non-leader forwards them.
- **Workers.**
  - `MembersResponse` gains the live workload records beside the node
    records.
  - `join.Server.Members` sends the list again whenever a node record or a
    workload record changes.
  - A worker keeps the latest list in memory only. Until the stream
    delivers one after a restart or a reboot, the worker runs what its
    files say (6.4, step 1).
  - A worker follows the leader's list or, when it knows no leader's
    address, any connected ranked peer's. A peer that has just joined holds
    only node records until its first merge, and one that was offline holds
    an old list: until that peer merges, for seconds, the worker may remove
    or bring back containers by its list. Like running on with no list yet,
    this is a price accepted for being easy to manage rather than highly
    available.
- **A worker made ranked** creates its store seeded with its latest
  workload records along with the node records. Seeded with node records
  alone, its reconciler would read an empty list and remove every container
  until the first merge.
- **Deploy** the new build to every node together. An older node's
  `records.Check` refuses a kind it does not know.

### 6.4 Running containers on a node

Each node runs one *workload reconciler*, as a task beside the others in
`runRole`, on ranked nodes and workers alike. It talks to its engine
through a small interface (6.9). This slice has one engine: Podman with
systemd. Its inputs are:

- the list of workload records: from the store on a node that holds it,
  and from the member stream on a worker;
- the node's latest Doctor results (6.5);
- the `homestead-*.container` files in `/etc/containers/systemd/`.

It runs a pass when the list changes, when the Doctor's results change,
and every 10 seconds. A pass:

1. **No list yet** (a worker whose stream has not delivered one since it
   started):
   - the node keeps running what its files say: it starts each
     `homestead-*.container` unit present, by step 4's rules, and reports
     those;
   - it writes and removes nothing, because "no list" is never treated as
     an empty list.

   So after a power cut, a worker runs its containers again without waiting
   for a ranked node, as the spec's "a node that cannot reach a leader keeps
   running its workloads" asks. The price is that a container removed while
   the worker was down runs until the list arrives.
2. **The node cannot run containers** (a Doctor check that containers need
   has failed, or the node is not Linux): touch nothing, and report every
   container as *blocked*, naming the reason.
3. **Make the files match the list.**
   - For each container, the file is `homestead-<name>.container`. Its
     content is one comment line saying Homestead wrote the file and will
     overwrite changes, then the stored file with `[Homestead]` removed.
   - **A longer start timeout** (my call): if the file sets no
     `TimeoutStartSec=` in `[Service]`, the written file gets
     `TimeoutStartSec=900` there, adding the section if needed. systemd's
     default of 90 seconds includes the image pull, which a large image
     over a Pi's Wi-Fi can exceed forever. A value the file sets wins.
   - A missing or different file is written atomically, by writing a
     temporary file in the same directory and renaming it, with mode 0600.
     It is readable by root alone, since environment values may be
     private (6.8).
   - A `homestead-*.container` file that is not in the list is removed
     after its unit is stopped.
   - **Homestead knows its own files by their first line,** the comment
     it writes, not by their name alone (my call). A file named
     `homestead-<name>.container` that lacks it was written by someone
     else: it is never removed or overwritten. A container whose file
     would overwrite it is *failed*: "a file Homestead did not write is
     called homestead-<name>.container".
   - If any file changed, systemd is reloaded (D-Bus `Reload`), which runs
     Podman's quadlet generator.
   - The files get no `[Install]` section added. The daemon starts them, at
     boot as at any other time.
4. **Start what should run.**
   - A container whose file changed in this pass is restarted
     (`RestartUnit` on `homestead-<name>.service`, which also starts it if
     stopped).
   - A container whose unit is inactive or failed is started. This happens
     at most once a minute per container, so one that keeps failing is
     retried slowly, not hammered.
   - This is the spec's "the cluster keeps each one running and restarts it
     if it stops". So a unit stopped by hand with `systemctl stop` starts
     again. To stop a container, remove it.
5. **Read and report** each container's state from its unit's `LoadState`,
   `ActiveState`, `Result` and `ActiveEnterTimestamp`:

   | Unit | Reported state |
   |---|---|
   | active | running, with *running since* |
   | activating (including the first image pull) | starting |
   | inactive | stopped (started by the next pass) |
   | failed | failed, with systemd's `Result`, e.g. `exit-code`, and when the next start is due |
   | not found after a reload | failed, with Podman's own reason, such as `Podman refused the file: unsupported key 'Memory' in group 'Container'` (6.12) |
   | (step 2) | blocked, naming the reason |

   Each container also reports its **restarts**: how many times it has
   stopped or failed and been started again on this node since the daemon
   last started there. That counts Homestead's own starts in step 4 plus
   systemd's own restarts (`NRestarts`), when the file sets `Restart=`.
   The count is kept in memory, so a daemon restart sets it to zero.

**Errors.** A write, D-Bus or reload error makes the affected containers
*failed*, with the error as the detail. It is logged at Error once until it
changes, following the daemon's existing `failureLog` pattern.

**Leaving.** When a node leaves the cluster, or finds itself removed, it
stops every Homestead unit and deletes every `homestead-*.container` file
before it wipes its data, then reloads systemd. If systemd cannot be
reached, it logs that and carries on leaving. Stopping the daemon alone
stops nothing: a node that cannot reach a leader keeps running its
containers (spec section 11).

**Other operating systems.** Only Linux runs containers in this slice. On
macOS the reconciler touches nothing and reports every container as
*blocked: containers run on Linux nodes only, for now*.

### 6.5 The Doctor

Each node runs its checks at start and every 60 seconds. A run that
changes a result wakes the reconciler. Each check has four parts:

- a name;
- whether it passed;
- what was found, e.g. `5.4.2` or `not installed`;
- for a failure, a one-line fix.

| Check | Passes when | Fix when it fails |
|---|---|---|
| Podman | `podman --version` runs and reports 4.4 or later. Quadlets need 4.4. The command is allowed because no other interface gives the installed version. | Missing on a Debian-family node (Debian, Ubuntu, Raspberry Pi OS, read from `/etc/os-release`): `sudo apt install podman`. Missing on Fedora: `sudo dnf install podman`. Missing elsewhere: "install Podman 4.4 or later". Too old: "quadlets need Podman 4.4 or later; this node has X". |
| systemd | the system bus answers, and systemd's manager reports its version | "containers need systemd as the init system, reachable on the system D-Bus" |

- **Both block the reconciler** (6.4, step 2) when they fail, and each
  failure counts as one problem.
- **A node that is not Linux** runs neither check. Its Doctor entry is one
  note, not a problem: "containers run on Linux nodes only, for now". The
  user cannot fix it, so it never counts toward the Overview's problems.

### 6.6 Wire and API

**`peer.proto` `Heartbeat`** gains two fields. They travel and are stored
like `usage`, and are not a table *change* (`OnChange`), because the page's
watches already wake on every heartbeat interval.

- `repeated Check checks`: name, ok, found, fix.
- `repeated WorkloadStatus workloads`: for each container in the node's
  current list:
  - name, state and detail;
  - `running_since`, a timestamp by the node's clock, set when running;
  - restarts;
  - `next_start`, when a failed container will be started again.

**`public.proto`.** `Node` gains `repeated DoctorCheck checks`, which is
empty for a node not heard from since the answering node started.

A new `WorkloadsService` has these calls:

| RPC | Does | Policy |
|---|---|---|
| `Create(name, from)` | `from` is fields or a file; refuses a name in use | `AccessWrite`, `Mutates` |
| `Update(name, version, from)` | replaces the definition; refused if `version` is not the stored one | `AccessWrite`, `Mutates` |
| `Remove(name)` | removes the container everywhere | `AccessWrite`, `Mutates` |
| `FieldsFromFile(file)` | fields, settings only in the file, problems | `AccessRead` |
| `FileFromFields(fields, current_file)` | the new file, or problems | `AccessRead` |
| `List()` | a `WorkloadsView` | `AccessRead` |
| `Watch()` | a stream of `WorkloadsView` | `AccessRead` |

- **`version`** is the stored record's stamp, so a stale Update is refused.
  Two people editing the same container cannot silently undo each other:
  the second save is refused with "this container changed since you opened
  it". That is my call.
- **Create and Update with fields** produce the file through
  `FileFromFields`. What is stored is always a file.
- **Conditional writes.** Create's refusal of a name in use and Update's
  version check happen on the leader under its write lock, in one step with
  the write. A new `Core.WriteIf` reads the key and checks a condition
  before writing, as `UpdateNode` already does for node records.
- **Request size.** The API's request limit (`maxRequestBytes`, 64 KiB
  today) rises to 256 KiB, so that a 64 KiB file fits in a JSON request.
- **The open cluster.** While the cluster is open (no admin password set),
  Create, Update and Remove are allowed with no credential, like every
  other call but token creation (owner, 2026-12-06). The cost is accepted:
  until a password is set, anyone on the home network can run any
  container, a privileged one included, as root on every node with Podman.
  The write scope is the spec's: "change workloads, volumes, secrets, and
  node settings".
- **`WorkloadsView`** lists, for each container:
  - its name, version, file, fields and settings only in the file;
  - its published TCP host ports, for the Open links;
  - for every APPROVED node: the node's id, name and hostname, plus its
    state, detail, running since, restarts and next start.

  A node with no heartbeat from it that mentions the container is *no
  report*, and a node that is not connected is *offline*.
- **The view wakes** on a `workload` record change, as `NodesService.Watch`
  wakes on its kinds, and on the membership interval.
- **Workers.** A worker forwards every public call, reads included, as it
  does today (cluster-core spec section 15). It holds no store, so it
  cannot check a caller's credentials. So the API reads the list only from
  the store, and the member stream's list feeds only a worker's reconciler.

### 6.7 Command-line tool

These follow the `secret set` pattern in `internal/cli`.

- `homestead workload add FILE` creates a container from a file. If the
  name is already in use, it replaces it (an Update at the current
  version). It prints one line: `Added container hello: one copy on every
  node with Podman.` or `Replaced container hello.`
- `homestead workload remove NAME` removes it.
- `homestead workload list` prints one row per container: its name, its
  image, and a summary such as `running on 6 of 7 nodes; node-5: blocked
  (Podman not installed)`.

### 6.8 The page

The nav becomes: Overview, Nodes, Workloads, Doctor, Settings.

The routes:

| Route | Shows |
|---|---|
| `#/workloads` | the list |
| `#/workloads/new` | the editor, for a new container |
| `#/workloads/<name>` | a container's page |
| `#/workloads/<name>/edit` | the editor, for an existing container |
| `#/doctor` | the Doctor |

They are added in `route.ts`, with render branches in `Frame.svelte`.

**The list (owner's layout A).**

- A *New container* button.
- One row per container: its name, its image, one dot per node coloured by
  state, "running on N of M", and a short note when any node is failed or
  blocked.
- A dot's tooltip names the node and its state. A row opens the
  container's page.

```
Workloads                                    [+ New container]
NAME     IMAGE                NODES
hello    busybox:1.37         ●●●●●●●  running on 6 of 7   1 can't run
whoami   traefik/whoami       ●●●●●●●  running on 5 of 7   1 failed
```

**A container's page.**

- At the top: the name, the image, the placement in words, "running on N of
  M nodes", and the *Edit* and *Remove* buttons. Remove asks for
  confirmation, naming the container and the number of nodes it will stop
  on.
- One row per node, with these columns:
  - **State**, in plain words. A blocked node links to the Doctor. A failed
    node shows the reason and "trying again in N s".
  - **Up for**, from *running since*.
  - **Restarts.**
  - **Open:** a link to `http://<hostname>.local:<port>/` for each
    published TCP port. The owner chose to add Up for and Open.
- Below, the definition on read-only Form and File tabs. The Form tab lists
  the settings only in the file.

**The editor.** New and Edit use the same editor.

- **Form tab:** the fields of 6.2, with add and remove buttons for each
  port and variable, then the settings only in the file, listed read-only
  with "edit them on the File tab".
- **File tab:** a monospace editor. Problems are shown by line number as
  you type.
- **New container** starts from a choice of a blank container or the hello
  world. A `.container` file can be dropped on the File tab.
- **Keeping the tabs in step.** Switching tabs, and pausing typing for half
  a second, calls `FieldsFromFile` or `FileFromFields` through the API. The
  page has no quadlet code of its own. While the file has a problem, the
  Form tab says to fix the file first.
- **Save** calls Create or Update. A refused Update ("changed since you
  opened it") offers to reload.

**The Doctor tab.**

- Nodes with a failed check come first.
- Each node lists its checks with a pass or fail mark and what was found.
  Each failure shows its fix as copyable text.
- Each node's heading shows its Homestead version, and a fix the node can
  run has a *Run on <node>* button (6.13).
- A disconnected node shows "offline", and its last results are not shown.

**The Overview** gains one line linking to the Doctor: `Doctor: all checks
pass`, or `Doctor: 1 problem on 1 node`. Offline nodes are not counted,
since the Overview already shows them.

**The header's health line** (`clusterHealth`) also counts Doctor problems
and failed containers, as the spec's "an unhealthy workload counts as
something wrong" asks. A blocked container is not counted again: its Doctor
problem already is. The non-Linux note is never counted. That is my call.

**Environment values are not secret.** The store, every node's quadlet
file and the API all hold them in plain text, and any read-scoped token can
see them. Until secrets come to workloads, the editor says so under the
Environment field. That is my call.

### 6.9 Keeping Docker possible

The owner wants Docker later. This slice does five things so that Docker
means adding an engine, not reshaping the store, the API or the page:

- **The record's kind is `container`,** not `quadlet` or `podman`.
- **The form's fields are things every engine has:** image, command, ports,
  environment. Docker maps each of them to its own API, and a Docker engine
  would refuse, by name, any setting that is only in the file. That is the
  rule the spec already sets for the Mac backend.
- **The reconciler drives an engine interface.** It applies the list,
  starts a container, reads its state, and cleans up on leave. Podman with
  systemd is the one implementation in this slice.
- **States, the API and the page speak of containers, not units or
  quadlets.** Only the words "with Podman" in the placement and the Doctor
  are Podman's.
- **The Doctor's checks belong to the engine.** A Docker engine would bring
  its own, and a node passes when it has an engine that can run containers.

### 6.10 The hello world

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

- **busybox is a multi-arch image,** so the same file runs on arm64 and
  amd64.
- **`Network=host`** makes the server listen on the node's own port 8088,
  with no bridge or port forwarding. A node whose firewall rules were
  changed by other software (Docker sets forwarding to drop) still serves
  it. Port 8088 is free on all seven test nodes.
- **The page shows no Open link for it,** because it publishes no port.

**A known gap.** A node whose firewall drops forwarded traffic, as
Docker's rules may, can run a container that publishes a port through
Podman's bridge network while the port does not answer from other
machines. systemd still reports the container as running. This slice does
not detect that. Verification step 5 records what the one such test node
(it has Docker installed) does. A Doctor check for it comes later.
- **`%H`** is systemd's hostname specifier. It is expanded when the unit
  starts, so the file names no machine.

### 6.11 Each node's Homestead version

The owner asked to see which version of Homestead each node is running
(2026-12-09).

- **The version** is the main module's version as `go build` records it in
  the binary: `Main.Version` from `runtime/debug.ReadBuildInfo`.
  - Today that is a pseudo-version naming the commit, such as
    `v0.0.0-20261205205953-1e615bf69afa`, with `+dirty` when the tree had
    uncommitted changes.
  - A tagged build would give its tag.
  - A build Go recorded no version for gives `(devel)`, and is reported
    as it is.

  No build flags are involved, so nothing has to be kept in step with the
  build. That is my call. A binary with no build information at all is an
  error at start.
- **The daemon logs its version** when it starts.
- **It travels in the heartbeat,** as `Heartbeat.version`, not in the
  node's facts. Facts are written to the node record once, when the node
  joins, so a version kept there would be wrong after the first upgrade. A
  heartbeat comes from the running daemon every 2 s, so it always names the
  build that is running. That is my call.
  - An empty version comes from a daemon built before this slice. It is
    accepted and shown as unknown, so a cluster can be upgraded one node at
    a time.
  - It is not a table change (`OnChange`). The node watch compares whole
    nodes at every membership interval, so a new version reaches the page
    within one interval.
- **`public.proto`.** `Node` gains `string version`:
  - this node's own version;
  - for a peer, the version in the last heartbeat this node has from it,
    as `reported_time` is;
  - empty for a node not heard from since the answering node started, and
    for a PENDING node.
- **The page.**
  - Each row of the node list shows the node's short version:
    - for a pseudo-version, the commit's first 7 characters, keeping
      `+dirty`;
    - otherwise the version as it is.

    The full version is the tooltip. A node with no version shows
    `version unknown`.
  - A node's page shows `Homestead <full version>` with its machine facts.
- **Left out,** my calls, to keep it small: the command-line tool, the
  Overview, and any warning that nodes run different versions.
- **The Doctor tab** shows it too (owner, 2026-12-09), in each node's
  heading, as the node list shows it. See 6.13.

### 6.12 Why Podman made no unit

The owner asked (2026-12-09) that the page say why, rather than point at
the node's journal, since the daemon can find out itself.

- **The reason comes from a dry run of Podman's generator.**
  - When a container's unit is not found after a reload, the daemon runs
    `/usr/lib/systemd/system-generators/podman-system-generator --dryrun`.
    It passes no other argument and keeps its own environment, so the dry
    run reads the same directories as systemd's run did.
  - The dry run's standard output, the units it would make, is discarded.
  - Its standard error has a line for each file it could not use.
- **What the dry run prints** was checked on 2026-12-09, on Podman 4.9.3,
  5.4.2 and 5.7.0. The generator is at that path on all three.
  - A refused file: `converting "homestead-whoami.container": unsupported
    key 'Memory' in group 'Container' in
    /etc/containers/systemd/homestead-whoami.container`.
  - A file that cannot be read: `error loading
    "/etc/containers/systemd/homestead-x.container", file contains line 1:
    …`.
  - Either line may begin with `quadlet-generator[PID]: `.
- **Picking the reason out.**
  - The reason is each line that names the file in double quotes, by its
    name or by its path, joined with `; `. From each line, remove:
    - the `quadlet-generator[PID]: ` prefix;
    - the `converting "…": ` prefix;
    - the `error loading "…", ` prefix;
    - a trailing ` in <the file's path>`.
  - Lines that name the file without quotes are not reasons. One is the
    warning that an image name is not fully qualified.
  - **If no line names the file,** the reason is the generator's other
    lines, except those beginning `Loading source unit file` or
    `Warning:`. Podman 5.4.2 stops at the first file it cannot read, so
    someone else's broken file can be why ours made no unit.
    - These lines are kept whole, but for the `quadlet-generator[PID]: `
      prefix. The other file's name is what the user needs to find it.
- **The detail** for each case:
  - When a line names the file: `Podman refused the file: <reason>`.
  - When the reason is from other lines: `Podman made no unit from the
    file, because of a problem elsewhere: <lines>` (my call, 2026-12-10).
    It must not read as a fault in the container's own file.
  - If no line gives a reason: `Podman's quadlet generator made no unit
    from the file, and its dry run gives no reason`.
- **One dry run per reload.**
  - The dry run reads every quadlet file on the node. So the reconciler
    runs it once after a reload, and its answer serves every container
    whose unit is not found (2026-12-10).
  - A container keeps its reason until the next reload, or until its unit
    is found. A reload by someone else can make the unit found; the reason
    is then dropped, so a later refusal is read afresh.
  - The dry run exits 0, or 1 when it found problems.
  - A dry run that fails is the container's failure, logged like the
    engine's other failures. It fails when:
    - the generator is not at that path;
    - it takes longer than 30 seconds;
    - it exits with any other code, which the detail names.

    The detail then says the reason could not be read, and why, in plain
    words: "took longer than 30 seconds", not Go's "context deadline
    exceeded".
- **A refused file leaves nothing running** (my call).
  - **Seen on the test cluster:** systemd kept the previous file's
    container running after the generator refused its changed file
    (`LoadState=not-found`, `ActiveState=active`), while the page said
    *failed*.
  - **The engine's State** now reads `ActiveState` for such a unit too.
  - **The reconciler stops it,** so the node runs what its file says or
    nothing, and the page tells the truth.
  - **Remove stops a container's unit whenever it is not inactive,**
    whether a file made it or not. Before this, a removed container could
    go on running, with nothing managing it.
  - **Coming back from a problem elsewhere** (my call, 2026-12-10).
    - While any container's unit is not found because of a problem
      elsewhere, the reconciler reloads systemd once a minute.
    - So once that file is fixed, the units come back and the containers
      start within a minute, with no reload by hand.
    - A refused Homestead file needs no such reload: fixing it on the page
      writes the file, and the write reloads.
  - **The cost:**
    - A bad edit stops the container on each node that refuses it, until
      the file is fixed. The page says why for each node.
    - On Podman 5.4.2, a broken file anywhere in the directory, Homestead's
      or not, stops every Homestead container on that node until it is
      fixed. A reboot would do the same, since the generator then makes no
      unit from any file.

### 6.13 Running a Doctor fix from the page

The owner asked for this on 2026-12-09. A button beside a Doctor fix runs
that fix on its node, and asks for a password when sudo needs one.

- **Which fixes have commands.** A fix can be run only when its node knows
  the exact commands. In this slice that is one case: Podman is missing on
  a Debian-family or Fedora node.
  - `doctor.Check` gains `Run [][]string`: the commands, in order. Each is
    an argument list, run with no shell.
  - **Debian family:** first `apt-get update`, then `env
    DEBIAN_FRONTEND=noninteractive apt-get install -y podman`.
    - It is non-interactive because no one is there to answer a question.
    - It uses `env` because sudo does not pass that variable on.
  - **Fedora:** `dnf install -y podman`.
  - **No other fix has commands,** so none gets a button: Podman too old or
    broken, systemd, an unknown OS.
  - `Check.Fix` is still the one-line text a person would type.
- **The node runs only its own fix.**
  - A request names the node and the check, never a command.
  - The node looks the check up in its own latest Doctor run. It refuses
    if the check passes now, or has no commands.
  - So no caller can make a node run anything else.
- **As which account.**
  - Under `homestead install`, the daemon runs as root, and it runs the
    commands directly.
  - A daemon running as another account runs each command with sudo:
    - `sudo -n true` tells whether sudo needs a password.
    - If it needs none, each command runs as `sudo -n -- <command>`.
    - If it needs one, the call answers that a password is needed, and
      names the account. The page asks for that account's password.
    - The node checks the password with `sudo -S -k -p '' true` before
      starting, and answers that sudo refused it if it did.
    - It then runs each command as `sudo -S -k -p '' -- <command>`, with
      the password written to its standard input.
  - **The password** is never stored, logged, or put in the run's output.
    It travels only over the TLS connections that the API and the nodes
    already use.
  - **A known limit** (my call to leave it). Suppose sudoers lets the
    account run one of the fix's commands with no password, by a
    per-command `NOPASSWD` rule, but not `true`. Then sudo does not read
    the password line for that command, and the line becomes the command's
    standard input.
    - It reaches only a command of the node's own fix, running on that
      node.
    - It needs both a daemon that is not root and that rule.
  - **Only an incorrect password is "refused".** sudo's other failures,
    such as an account that is not in sudoers, are errors in sudo's own
    words, so the page does not ask for the password forever.
  - **A daemon that is not root, on a node without sudo,** is refused:
    "this node's Homestead runs as <account>, which is not root, and the
    node has no sudo".
- **The run.**
  - A node runs one fix at a time.
  - A run goes on to its end whatever the caller does: closing the page
    must not stop apt half-way.
  - It ends after its first command that fails, or after 30 minutes,
    when it is killed.
  - A daemon restart also ends a run, since the run is the daemon's child.
  - **What the node keeps of its latest run,** in memory, until its next
    run or a daemon restart:
    - the check and the commands;
    - when it started and ended;
    - the exit code, or the error;
    - its output.
  - **The output** is standard output and standard error together:
    - each command's output follows a `$ <command>` line;
    - the node keeps the last 64 KiB;
    - it is made valid UTF-8.
  - **When it ends, the node runs the Doctor at once.** The check then
    passes, and the reconciler starts the containers without waiting up to
    60 seconds.
  - **Logging.** The node logs each run at Info: the check, the commands
    and the caller's address, and then its end, with the exit code.
  - **Not recorded in the store** (my call). The user chooses which fix
    runs, not what it runs. Saving a container is not recorded either.
- **How the call reaches the node.**
  - Two calls: `NodesService.RunFix(node_id, check, password)` and
    `NodesService.FixRun(node_id)`.
  - **Who may call.** Both are `AccessSession`: they need the web login,
    as the architecture's section 14 asks of running things on a node.
    No token allows them until shell-scoped tokens exist. On an open
    cluster, they are allowed with no credential, as every call is (6.6).
  - **Neither writes the store.**
    - A node that holds a store authenticates the call. If it is the
      target, it serves the call itself. Otherwise it calls the target over
      the node connections: `PeerService.RunFix` and `PeerService.FixRun`.
    - A worker forwards both calls to the leader, as it forwards every
      call.
  - **Errors.** A node that is not connected: Unavailable, "<node> is
    offline". An unknown node: NotFound.
  - **`RunFix` answers one of:**
    - started;
    - a password is needed, naming the account;
    - sudo refused the password;
    - a run is going already. The page then shows that run.

    It is an error when the check passes now, or has no commands.
  - **`FixRun`** answers with the node's latest run, or with none.
- **Wire.**
  - The heartbeat's check gains `run`: the commands, as argument lists.
  - `DoctorCheck` gains `run`: each command as one line, shell-quoted,
    for the page to show.
- **The page.**
  - **Version.** Each node's heading on the Doctor tab shows its Homestead
    version, short, with the full version as its tooltip, as in the node
    list (6.11).
  - **The button.** A failed check that has commands gets a *Run on <node>*
    button beside its fix. It asks for confirmation, listing the commands
    that will run.
  - **A password.** When one is needed, the page shows a password field:
    "<node>'s Homestead runs as <account>, and sudo needs its password". If
    sudo refuses it, the page says so and asks again.
  - **The output.** While the run goes on, and after it ends, its output
    shows under the check, updated every second. Its end follows: "finished",
    or "failed with exit code N".
  - **Following a run ends** (2026-12-10, from the final review):
    - when it ends;
    - when the node answers that it has no run: "<node> has no run now;
      its Homestead may have restarted";
    - when asking fails: "can't tell how the run is going: <error>". The
      page never goes on saying "running" over output it can no longer
      read.

    A run already going on the node (the busy answer) shows only while it
    goes on. Once it ends, its end shows as any run's does.
  - **The check's own result** updates from the node's next Doctor run.
- **Left out** (my calls): cancelling a run, runs from the command-line
  tool, and showing runs started from another page.

## 7. Spec amendments

These go in the same commit as this design, beside those already made on
2026-12-06.

- **Section 16.** This slice brings creating, editing and removing
  containers on the page forward from project 5, the full web UI (owner,
  2026-12-09).
- **Section 11, Kinds.** The container kind is written as a quadlet file
  and run by an engine, Podman for now. Its record kind is `container`.

## 8. Verification

**Unit tests**, on the Mac and on the boards:

- definition parsing: the section is stripped while continuations and
  comments survive, and every refusal in 6.1 is tested;
- `internal/quadlet`:
  - fields from a file, and a file from fields;
  - the round trip of every example and test file, byte for byte;
  - edits that touch only their own lines;
  - each kind of setting that is only in the file;
  - problems with line numbers;
- `records.Check` for the new kind;
- the reconciler against a fake engine and a temporary directory:
  - no list yet;
  - blocked;
  - write, replace and remove;
  - a foreign file left alone;
  - the once-a-minute start limit;
  - the state mapping;
  - running since and restarts;
- parsing Podman's version, and choosing the fix and its commands from
  `/etc/os-release`;
- picking the reason out of the generator's dry run, and stopping a unit
  whose file was refused;
- running a fix: as root, with sudo with and without a password, a refused
  password, one run at a time, the time limit, the output limit, and the
  Doctor running again afterwards;
- `RunFix` and `FixRun` through the API: the policy, forwarding to the
  target node, and refusing a check that passes or has no commands;
- heartbeat encode and decode;
- reading the build's version, and each node's version in the views and on
  the page;
- the views, and Update's version check;
- the CLI commands;
- the page's routes.

**On the test cluster.** I run all of this myself, with screenshots from a
headless browser:

1. Deploy one build to all seven nodes. The node list shows the same
   version on every node, the commit that was built.
2. The Doctor tab shows the six nodes with Podman passing, and the board
   without Podman failing its Podman check with the `apt` fix. The Overview
   shows 1 problem.
3. Before adding anything, record a listing and checksums of the system
   quadlet directory on every node.
4. Run `homestead workload add examples/hello.container`.
   - Within about 30 seconds the list shows *running on 6 of 7*.
   - The container's page shows *blocked* on the seventh node, linked to
     the Doctor, and the list notes *1 can't run*.
   - On each of the six, `curl http://<node>.local:8088/` answers `hello
     from <hostname>`.
5. On the page, create `whoami` from the Form tab (image
   `docker.io/traefik/whoami`, port 8089 → 80).
   - Its File tab shows the file the form wrote.
   - It runs, and its Open links answer.
   - Add `Memory=128m` on the File tab: the Form tab lists it as only in
     the file. Save, and the change reaches every node.
   - A node whose Podman is older than 5.7 refuses `Memory=`. On each such
     node, the container's page gives Podman's reason, and the previous
     container is stopped there (6.12). Remove `Memory=` again, and
     the container runs everywhere.
6. Run `systemctl stop homestead-hello` on one board. It runs again within
   about 10 seconds, and its page shows one restart there.
7. Install Podman on the seventh board with the Doctor's *Run on* button.
   - The Doctor tab shows each node's version.
   - The page shows apt's output as it runs, then "finished".
   - Within about a minute, the board's Podman check passes and both
     containers run there.
8. Have a board leave the cluster. Its `homestead-*` files are gone and its
   units stopped. Rejoin it, and both containers run there again.
9. Remove `whoami` on the page and `hello` with the command-line tool.
   - Every `homestead-*` file is gone and the units are stopped.
   - Every other file in every node's quadlet directory is byte-for-byte as
     recorded in step 3.

## 9. Left to the builder

- **Package layout,** beyond `internal/quadlet`. A suggestion:
  `internal/doctor` for the checks; `internal/workload` for the reconciler
  and the engine interface, with the Podman-and-systemd engine behind it so
  the reconciler's tests can fake it.
- **Proto field numbers,** and message names beyond those named here.
- **Exact wording** on the page and in the CLI, within the meanings above.
- **How the reconciler reads its list** on a worker versus a ranked node:
  one small interface over both sources.
- **The editor's look,** within the layout above and the page's existing
  style.
