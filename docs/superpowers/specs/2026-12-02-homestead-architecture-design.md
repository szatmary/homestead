# Homestead: architecture and feature design

Date: 2026-12-02
Status: approved 2026-12-02
"Homestead" is a working name taken from the project folder.

## 1. Intent

Homestead is a single control point for the computers on a home network. One
daemon is installed on every machine. The daemons find each other, form a
cluster, and together run workloads (containers and plain processes), provide
storage to those workloads, and show the whole network in one web UI.

It is shaped like Kubernetes but is explicitly not mission critical. **The
goal is that a home network is easy to manage, not that it is highly
available.** When a feature that keeps things running through a failure
would make the system harder to understand or operate, Homestead leaves it
out: the workload waits, the web UI says why, and the user decides. Where
strict correctness would cost a lot of complexity or extra hardware,
Homestead chooses the simpler behaviour and documents what can go wrong.

## 2. Goals, non-goals, anti-goals

### Goals

- One Go daemon binary that runs on small machines (Raspberry Pi) and on full
  Linux and macOS computers.
- Daemons discover each other on the LAN without configuration.
- One place to see and control everything: a web UI served by the cluster.
- Run quadlets as containers on Linux (Podman) and on macOS (Apple's built-in
  container runtime), and run plain processes on both.
- Workloads belong to the cluster, not to one computer. The cluster decides
  which machine runs each one.
- Stateless workloads move to another machine when their machine dies.
- Storage that follows a workload to whichever machine runs it.
- A single source of truth for cluster state.
- A shell on any machine from the web UI or command line.
- A documented API, and an MCP server so an AI assistant can operate the
  cluster.
- All daemon-to-daemon traffic secured by certificates from a cluster CA.
- Works with one, two, or many machines. No minimum cluster size.

### Non-goals

- High availability for stateful workloads. If the machine holding a volume
  is down, workloads using that volume wait until it returns.
- Timed (cron-style) jobs. Workloads are long-running quadlets and
  applications.
- Exactly one copy of a workload at all times. A network split can briefly
  produce two (section 6).
- Strict consistency during a network split (see section 6).
- Multi-site or internet-spanning clusters, and access from outside the
  house. One LAN.
- A private overlay network between workloads.
- Multi-user access control. One household, one admin role.
- Windows. It may come later and should not be designed out, but nothing is
  built or tested for it.
- Running the daemon under TinyGo (see section 3).

### Anti-goals

These would make the project a failure even if it worked:

- Requiring three always-on machines before the cluster is useful.
- Needing an operator's attention after a reboot or power cut (typing a
  passphrase, re-joining nodes by hand).
- Becoming as heavy to run or understand as the system it imitates.

## 3. Constraints

- **Language:** Go, standard toolchain. TinyGo was considered for the daemon
  and rejected: its networking, TLS, and reflection support rule out the
  libraries the daemon needs, and a Raspberry Pi runs standard Go without
  trouble. TinyGo remains relevant for microcontroller clients, which are on
  the future list.
- **Quadlets are a Linux and systemd feature.** macOS has neither, so on a
  Mac the daemon reads the same quadlet file and runs it through Apple's
  container runtime itself. The workload layer has more than one backend
  from the start.
- **No CPU emulation.** A container runs only on a node whose CPU
  architecture the image supports. Mac nodes are arm64 only; x86 images are
  never placed on them.
- **Privileges:** the daemon needs root (or equivalent) on nodes that mount or
  export storage and on nodes that install system-level quadlets.
- **Small machines:** memory and CPU use must be modest enough for a Pi that
  is also running real workloads.

## 4. Concepts

| Term | Meaning |
|---|---|
| Node | One machine running the daemon, identified by a UUID created at install. |
| Cluster | The set of approved nodes sharing one CA and one store. |
| Leader | The one node that currently accepts writes to the store and runs the scheduler. |
| Leader-eligible node | A node allowed to become leader. It holds a full copy of the store and can decrypt its secrets. |
| Worker node | A node that is not leader-eligible. It runs workloads and reports status. |
| Store | The cluster's source of truth: desired state, membership, secrets, volumes. |
| Workload | Something the cluster keeps running: a quadlet or an application. |
| Scheduler | The part of the leader that decides which node runs each workload. It has nothing to do with clocks or timed jobs. |
| Volume | A named piece of storage that workloads attach to. |
| Secret | A named encrypted value in the store. |

## 5. Architecture overview

```
          Browser / CLI
               |
        (login, HTTPS)
               |
   +-----------v-----------+        +-----------------------+
   |  Node A  (leader)     | <----> |  Node B (eligible)    |
   |  store (read/write)   |  mTLS  |  store (full copy)    |
   |  scheduler            | stream |  workloads            |
   |  CA signing           |        +-----------------------+
   |  workloads            |
   +-----------^-----------+        +-----------------------+
               |       mTLS stream  |  Node C (worker)      |
               +------------------> |  workloads only       |
                                    +-----------------------+
```

Every daemon contains the same components; a node's role decides which are
active:

- **Discovery:** announces the daemon on the LAN and finds others.
- **Membership:** heartbeats, the list of live nodes, and each node's rank.
- **Store:** the replicated source of truth.
- **Scheduler** (leader only): compares desired state with reported state and
  assigns workloads to nodes.
- **Workload runner:** starts, stops, and watches workloads on this node.
- **Volume manager:** mounts and exports volumes on this node.
- **Secrets:** encrypted values in the store and their delivery to workloads.
- **Node information:** reports this machine's hardware and its live CPU,
  memory, disk, and GPU usage (section 15).
- **Names and proxy:** announces workload and cluster names on the LAN and
  forwards web requests to the node running the workload (section 12).
- **API:** served by every node; writes are forwarded to the leader. The web
  UI, command-line tool, and MCP server are its clients (section 13).
- **Shell:** starts shells on this node for remote sessions (section 14).

Daemons talk to each other over direct connections that require a cluster
certificate at both ends. There is no message bus in the design. The leader
streams store changes to other nodes in order, and nodes stream status back.

## 6. Leader election

### The rule

The leader is the live, leader-eligible node with the lowest rank. There is no
voting and no quorum.

### Rank

Rank is the tuple **(user priority, capability tier, UUID)**, compared left to
right, lowest first.

- **User priority:** set by the user per node, defaulting to a neutral middle
  value. A setting of "never" removes the node from eligibility.
- **Capability tier:** detected by the daemon at startup from CPU cores,
  memory, and wired versus wireless networking. It is coarse (three or four
  tiers) so small differences don't reorder nodes. A machine that has a
  battery is placed in the bottom tier whether or not it is plugged in, so
  the tier never changes while the daemon runs.
- **UUID:** the tiebreaker.

Each node advertises its own rank in its heartbeat. Nodes never estimate
another node's rank, so all nodes compare the same values.

### Probation

A node becomes eligible only after it has been up and fully synced with the
store for a set period. This does two jobs: a new leader always has current
state, and a machine that keeps rebooting does not keep taking leadership.

Uptime is deliberately not part of the rank. It changes continuously and nodes
would disagree about it.

### What can go wrong

Without a quorum, a network split can produce two leaders, one on each side.
This is accepted. The consequences and their handling:

| Consequence | Handling |
|---|---|
| A stateless workload is started on both sides. | Tolerated. When the sides rejoin, the scheduler stops the extra copy. |
| Both sides accept store changes. | When the sides rejoin, the store merges per item with a newest-edit-wins rule. |
| Two copies of a workload start against one shared volume. | Cannot happen with the default failover setting, *stay put*. The user can choose otherwise per workload (section 11). Homestead writes no lock files to storage. |
| Both sides sign certificates. | Harmless. Both hold the same CA key. |

## 7. Store

- Holds desired state (workloads and their placement rules), membership and
  node settings, volume definitions, and secrets.
- Only the leader accepts writes. Every leader-eligible node holds a full
  copy, received as an ordered stream of changes from the leader.
- Worker nodes hold no copy. They receive their own assignments.
- Actual state (what is running where) is reported by nodes and is not
  desired state. The scheduler reconciles the two.
- After a split, the two copies merge per item, newest edit wins. Deletions
  must be recorded so a merge cannot bring a deleted item back.

## 8. Security

- **Cluster CA:** created when the first node is initialized. Every node holds
  a certificate signed by it. Every daemon-to-daemon connection requires a
  valid certificate from both ends.
- **Discovery is untrusted.** It only reports that a daemon exists at an
  address. Trust comes from certificates alone.
- **Membership is checked as well as the certificate.** A node must be in the
  store's member list. Removing a node there locks it out immediately.
- **Certificates are short-lived** (weeks) and renewed automatically by the
  leader.
- **The CA key is stored in the secrets system** (section 9) and is therefore
  present on every leader-eligible node. Anyone with root on such a node
  controls the cluster. The "never lead" setting is the tool for machines the
  user trusts less.
- **The user is separate from the nodes.** The web UI requires a login once
  the admin password is set (section 13, "Login"). The command-line tool has
  its own credential. A node certificate cannot be used to act as the admin.

### Adding a node

1. The user installs and starts the daemon on the new machine.
2. The daemon discovers the cluster, or is given the address of an existing
   node, and asks to join. It prints a short code.
3. The node appears in the web UI as pending, showing the same short code.
4. The user checks that the codes match and approves.
5. The leader signs the node's certificate and adds it to the member list.

## 9. Secrets

The minimum system that the CA key can live in.

- Secrets are named values in the store. Values are encrypted with a
  cluster data key. The store itself contains only ciphertext.
- No key file is shared between machines. The data key is kept in the
  store, wrapped separately for each leader-eligible node with that node's
  public key. A node unwraps its own copy with a private key that never
  leaves it.
- The data key is replaced automatically when a leader-eligible node is
  removed or demoted, so that machine cannot read anything written
  afterwards.
- Nodes start unattended. No passphrase is needed after a reboot. This
  protects backups and store dumps; it does not protect against root on a
  leader-eligible node.
- Operations: set, delete, list names, and read (daemons only). In the web
  UI, values are write-only.
- Worker nodes hold neither the store nor a wrapped data key. When a workload is
  assigned, the leader sends the node only the secrets that workload names.
  The daemon keeps them in memory and passes them to the workload as a Podman
  secret or a file on a RAM disk.
- System secrets, starting with the CA key, are flagged internal. They cannot
  be attached to a workload or sent to a worker node.
- A node promoted to leader-eligible is given its own wrapped copy of the
  data key in the store.

Initialization order on the first node: create the node's keys, create the
data key and wrap it for this node, create the CA, store the CA key as the
first secret, issue the node its own certificate.

## 10. Storage

Volumes are objects in the store, separate from workloads. A workload names
the volumes it needs. The daemon on the node running the workload makes each
volume available at the right path before the workload starts.

| Kind | Where the data lives | Behaviour when the workload moves |
|---|---|---|
| Network share | An existing NFS or SMB server, such as a NAS | The new node mounts the share. |
| Node-hosted | A disk on one node | The hosting node exports it; the new node mounts it. |
| Local | The node running the workload | It does not move. The workload is pinned to that node. |
| Migrating | Local disk on the node running the workload | On a planned move, the daemon stops the workload, copies the data to the new node, and starts it there. |

- **Migrating volumes exist because of databases.** SQLite and similar
  engines are unreliable on NFS and SMB, and most self-hosted applications
  use them.
- **No replication.** If the machine holding a volume is down, workloads that
  need it wait until it returns.
- **No lock files on storage.** Homestead never writes locks or leases onto
  a volume. Whether two copies of a workload can ever write to the same
  shared storage is decided by the workload's failover setting (section
  11).
- **Node-hosted volumes have a natural gatekeeper.** The daemon on the
  hosting node exports the volume to one node at a time and keeps that in
  memory. A second node is refused until the first is released.
- **Exports use the operating system's NFS server and client,** driven by the
  daemon. The daemon does not contain its own file server.
- **Exports are restricted** to the specific node that needs them.

## 11. Workloads

- **Definition format:** an ordinary quadlet file plus one extra section
  holding cluster settings: allowed nodes, secrets, volumes. The
  daemon reads and strips that section and hands the rest to Podman on the
  chosen node. Non-container workloads use the same file shape with a command
  in place of an image. The section is named `[Homestead]` (first-workload
  design, 2026-12-06).
- **Backends:**
  - *Linux containers:* the quadlet is handed to systemd and Podman. The
    daemon does not link Podman's Go packages (owner, 2026-12-03). The
    designer's recommendation for the Workloads design:
    - write the quadlet into the system quadlet directory, then reload and
      start the unit through systemd's D-Bus interface;
    - read container state and health from Podman's REST API on its local
      socket;
    - read logs from the journal;
    - run the `podman` command only where no interface exists.

    The first workload slice (2026-12-06) reads state from the systemd unit
    over D-Bus. The Podman REST API comes with health checks, which need
    the container detail it gives.
  - *macOS containers:* the daemon translates the quadlet's container
    settings into a call to Apple's container runtime, which runs each Linux
    container in its own lightweight virtual machine, and supervises it
    directly. Only some quadlet settings can be translated. A workload that
    uses a setting the Mac backend cannot honour is rejected for Mac nodes
    with an error naming the setting; it is never run with the setting
    silently dropped. Which settings are supported is settled in the
    Workloads design, against the runtime's real capabilities.
  - *Applications:* plain supervised processes on Linux and macOS.
- **A third kind, virtual machines, is planned but deferred** (see the
  future list). The workload layer must therefore treat the kind of a
  workload as an open set: the store, scheduler, API, and UI handle
  workloads generically, and only the backend on the node knows how a given
  kind is run. Adding the VM kind later must not require reshaping those
  parts.
- **Architecture is a placement rule.** Every node reports its operating
  system and CPU architecture. The scheduler places a container only on a
  node the image has a build for.
- **Kinds:** two, both long-running. A *quadlet* is a container run through
  Podman. An *application* is a program run directly on the node. The cluster
  keeps each one running and restarts it if it stops. There are no timed
  jobs. The container kind is written as a quadlet file and run by an
  engine, Podman for now; its record kind is `container`, so that a second
  engine, Docker, can be added later (2026-12-09).
- **Placement:** workloads may restrict which nodes they run on. Each node
  has a setting meaning "run nothing here unless a workload asks for this
  node by name". This is separate from leader eligibility; a node can have
  either, both, or neither. The first placement built is *every node*: one
  copy on each node that can run the workload (owner, 2026-12-06).
- **Health checks.** Running is not the same as working: a container can be
  up while the program inside it is hung. A workload may declare a health
  check, which is a command or a web request that must succeed, with an
  interval and a number of allowed failures.
  - A quadlet declares it with Podman's own health-check settings, so
    existing quadlet files work unchanged. An application declares the same
    thing in the cluster section of its file.
  - On Linux containers, Podman runs the check and the daemon reads the
    result. On macOS containers and for applications, the daemon runs the
    check itself. The result means the same thing everywhere.
  - Each workload reports one of: *healthy*, *unhealthy*, *starting*, or
    *no check declared*. This is part of actual state and is not stored.
  - The web UI shows it on the workload's row and detail page, and an
    unhealthy workload counts as something wrong in the cluster-wide
    status.
  - By default an unhealthy workload is only reported. Restarting it
    automatically is a per-workload option the user turns on.
  - An unhealthy workload is never moved to another node because of its
    health. Moving is governed only by the failover setting.
- **Failover is a per-workload setting chosen by the user,** with two
  values:

  | Setting | When the workload's node is unreachable |
  |---|---|
  | **Stay put** | The workload is not moved. It waits for its node, and the user can move it by hand with one action in the web UI. |
  | **Move automatically** | After a grace period the leader starts it on another suitable node. |

  - Defaults: *move automatically* for a workload with no shared volume,
    *stay put* for one with a shared volume.
  - A node that cannot reach a leader keeps running its workloads. It never
    stops them on its own.
  - *Move automatically* can therefore leave two copies running if the
    original node was cut off and not dead. For a workload with no shared
    storage that is harmless, and the extra copy is stopped when the node
    reconnects. A user who sets it on a workload with shared storage
    accepts that two copies may write to it at once; the web UI says so
    when the setting is chosen.
  - Homestead does not try to make automatic failover safe for shared
    storage. That would need lock files on the storage or majority
    counting, and both add more to understand and operate than the feature
    is worth here.
  - Workloads with local or migrating volumes always wait for their node,
    whatever the setting.

## 12. Networking

### Reaching a workload that can move

- **Workload names.** Every workload gets a name on the LAN of the form
  `<workload>.local`, announced by the daemon on the node currently running
  it. It uses the same zero-configuration mechanism as discovery, so the
  router needs no changes. When a workload moves, the new node announces the
  name and the old one stops.
- **Cluster name.** The cluster itself has one name, `homestead.local`,
  announced by the leader. It is the address the user types into a browser.
  One machine owns it at a time; during a network split the second leader
  is reached at its own hostname instead.
- **Built-in web proxy.** Every node runs a proxy for web workloads. Any node
  accepts a request, identifies the workload from the requested name, and
  forwards it to the node running that workload. The proxy can serve HTTPS
  with certificates from the cluster's web CA, so workloads do not each need
  their own. Browsers only accept those certificates without a warning on
  devices where the user has installed the web CA certificate.
- **Limit:** `.local` names do not cross VLANs or routed subnets.

### Workloads talking to each other

- There is no overlay network. Workloads publish ports on their host, as in
  an ordinary quadlet, and find each other by workload name.
- **Ports are a placement rule.** A workload declares the host ports it
  needs, and the scheduler never places two workloads that need the same
  port on one node.
- Traffic between workloads on different machines crosses the LAN as the
  workloads send it. Homestead does not encrypt it.

### Access from outside the house

Out of scope. Homestead exposes nothing to the internet. Remote access is
left to a VPN the user already runs.

### Discovery across subnets

Automatic discovery does not cross VLANs or routed subnets. A new node can
instead be given the address of an existing node when it is started. The
rest of the join flow is unchanged: it still appears as pending and still
needs approval.

### Trusted HTTPS on a domain the user owns (optional)

A user who owns a domain can have certificates that every browser already
trusts, with nothing installed on their devices and nothing exposed to the
internet. It is off by default; a cluster works with no domain at all, and
the `.local` names keep working beside it.

- **Setup:** in Settings, the user enters a domain or subdomain (for
  example `home.example.com`) and an API token for their DNS provider. The
  token is stored as a secret.
- **Certificate:** the leader obtains one wildcard certificate for that
  domain from Let's Encrypt, proving control through a DNS record created
  with the provider's API (the DNS-01 challenge). No machine in the house
  needs to be reachable from outside.
- **Names:** the leader maintains a wildcard DNS record at the provider
  pointing at the local addresses of live nodes, and updates it when nodes
  come and go. The cluster is `homestead.<domain>` and each workload is
  `<workload>.<domain>`. Because any node forwards a request to the right
  one, the record does not change when a workload moves.
- **Serving:** every node serves the certificate for names under the
  domain. The certificate and its private key are a system secret,
  delivered to worker nodes the way workload secrets are.
- **Renewal:** automatic, by the leader. It needs internet access. If
  renewal keeps failing, the web UI says so well before expiry.
- **What it changes for security:** browsers no longer need to trust the
  cluster's web CA. A removed machine that knows the web CA key can no
  longer impersonate the web UI to a browser that uses the domain name.
- **Limits:**
  - The DNS provider must have an API.
  - Some routers refuse public names that resolve to private addresses and
    need an exception for the domain.
  - The wildcard certificate is recorded in public certificate logs. The
    individual workload names are not.

## 13. API and its clients

There is one API. The web UI, the command-line tool, and the MCP server are
all clients of it, and none of them can do anything the API cannot.

### API

- Every node serves it. Reads are answered locally where the node has a store
  copy; writes are forwarded to the leader.
- It is versioned and documented, and intended for the user's own scripts and
  tools as well as Homestead's own clients.
- It offers live streams (state changes, logs, shell sessions) as well as
  request and response calls.
- Callers other than the logged-in web UI authenticate with an API token.
  Tokens are created and revoked in the web UI and stored as secrets.
- Each token carries a scope:
  - **read:** see state and logs.
  - **write:** change workloads, volumes, secrets, and node settings.
  - **shell:** open shells and run commands on nodes (section 14).
- Secret values are never returned by the API under any scope.

Scopes are not multi-user access control, which remains a non-goal. They
exist so that a script or an AI agent can be given less than full control.

### Web UI

- **Delivery:** compiled into the daemon binary and served by every node at
  `homestead.local`. Nothing is installed separately.
- **Construction:** a browser application (TypeScript with a light
  framework) built to static files and embedded in the binary. It does
  everything through the public API and has no private path into the
  daemon. A JavaScript toolchain is needed to build the daemon, not to run
  it.
- **Login:** a single admin password.
  - A new cluster has no password, and is open until one is set: the UI
    needs no login, and a red banner across the top says that anyone who
    can reach it can manage the cluster. The banner sets the first password,
    with no code. From then on the UI needs a login. No API token can be
    made while the cluster is open, so no credential made then outlives it.
    (Owner's decision, 2026-12-04. It replaces the first design: a one-time
    setup code printed when the first node was initialized, and no period in
    which the UI was open to whoever found it.)
  - `homestead reset-password` prints a one-time setup code, with which the
    UI sets a new password.
  - The password is stored as a slow hash in the secrets system.
  - Failed attempts are rate-limited.
- Shows nodes with their live CPU, memory, disk, and GPU usage, the current
  leader, workloads, volumes, and secret names, and updates live.
- Is where nodes are approved, removed, and configured, where workloads are
  edited, and where API tokens are managed.
- Includes a terminal for the remote shell.
- **Layout:** a sidebar and a home page.

  ```
  ┌───────────┬──────────────────────────────────────────────────────────┐
  │ Homestead │                                    ● all healthy     ⏻  │
  ├───────────┼──────────────────────────────────────────────────────────┤
  │ Overview  │ ⚠ 1 node waiting for approval: "mac-studio"   [Review]  │
  │ Nodes     │                                                          │
  │ Workloads │ NODES                                                    │
  │ Volumes   │  ● nuc-office  leader    CPU 34%  MEM 6.1/16G  DISK 41%  │
  │ Secrets   │                          GPU 12%  4 workloads      [>_]  │
  │ Activity  │  ● pi-garage   eligible  CPU  8%  MEM 1.9/8G   DISK 67%  │
  │ Settings  │                          GPU  —   2 workloads      [>_]  │
  │           │  ○ pi-attic    offline since 09:14                       │
  │           │                                                          │
  │           │ WORKLOADS                                                │
  │           │  ● whoami        running   nuc-office   whoami.local  ↗  │
  │           │  ◐ photos        waiting   pi-attic (volume offline)     │
  │           │  ✕ backup-agent  failed    nuc-office   restarted 3×     │
  └───────────┴──────────────────────────────────────────────────────────┘
  ```

  - The home page answers "is anything wrong?". The header carries one
    status for the whole cluster. Anything needing the user's attention is
    a banner at the top.
  - Nodes and workloads both appear on the home page. Each row shows state,
    role or location, and the one fact that explains a problem. Node rows
    show live usage with a small trend graph.
  - `[>_]` opens a shell on that node. `↗` opens the workload's address.
  - *Nodes, Workloads, Volumes, Secrets:* a list and a detail page for each.
    A workload's detail page has its quadlet file in an editor, live logs,
    start, stop, and move, and a shell into the container.
  - *Activity:* a record of events: leader changes, workloads moved, shell
    sessions, nodes joining.
  - *Settings:* API tokens, the admin password, and the cluster CA
    certificate to download for the user's devices.

### Command-line tool

Covers the same operations for scripting, including opening a shell.

### MCP server

- Built into the daemon and served by every node alongside the API, so an AI
  assistant can inspect and operate the cluster.
- It is a thin layer over the API. Each tool maps to an API call, and each
  project in the build order adds the tools for the features it adds.
- It authenticates with an API token and is limited by that token's scope. A
  read-scoped token gives an assistant a look-but-don't-touch view.
- Running commands on a node is offered as a tool only to shell-scoped
  tokens.
- Workload logs and command output are untrusted text. They can contain
  instructions aimed at the assistant reading them. The MCP server returns
  them clearly marked as data, and this risk is the main reason scopes exist.

## 14. Remote shell

The user can open a shell on any node from the web UI or the command line
without setting up SSH.

- The daemon on the target node starts the shell and streams it through the
  API. The session travels over the same certificate-secured connections as
  everything else, so the user can reach any node through any other node.
- Two targets: a shell on the node itself, and a shell inside a running
  container workload.
- Each node has a setting for which account node shells run as, and a switch
  to turn node shells off for that machine.
- Opening a shell requires the web UI login or a shell-scoped token.
- Every session is recorded in the store: who, which node, when, how long.
  Session contents are not recorded.
- The shell depends on the daemon. It does not replace SSH for repairing a
  machine whose daemon is down.

Remote shell makes the admin login equivalent to shell access on every
machine in the house. That is the purpose of the feature, and it raises the
importance of the web UI login design.

## 15. Node information

Every daemon reports basic information about its machine, shown in the web
UI and available through the API and MCP server.

- **Fixed facts,** gathered at startup: operating system and version, CPU
  model, core count, architecture, total memory, disks and their sizes, and
  any GPU. These are the same facts the capability tier is computed from.
- **Live usage,** sampled every few seconds: CPU, memory, disk space per
  disk, and GPU usage and GPU memory.
- **GPU is reported where the platform exposes it.** Support differs by
  vendor and operating system. A node whose GPU cannot be read reports that
  GPU usage is unavailable; it does not report zero.
- **Usage is not kept in the store.** It changes constantly and is not part
  of the source of truth. Nodes send it with their status, and the node
  serving the UI holds a short recent history in memory (about an hour) for
  small trend graphs. It is lost on restart.
- There is no long-term metrics database.

## 16. Build order

Six projects, each with its own detailed design, plan, and working result.

1. **Cluster core.** First-node setup, data key, CA, minimal secrets store,
   discovery, the join and approve flow, certificate issue and renewal,
   joining by address, the `homestead.local` cluster name, heartbeats,
   membership, leader rule, replicated store and its merge rule, node
   information and live usage,
   the API with setup-code and password login and scoped tokens, a bare web page (nodes, leader,
   approve, remove), and a small command-line tool.
   *Done when:* three machines find each other, and unplugging the leader
   makes another take over with the same state.
2. **Remote access.** The remote shell on nodes, and the MCP server with
   tools for everything the core offers.
3. **Workloads.** Both backends, reconciliation, placement, secrets delivery,
   health checks, the failover settings, shells inside containers, workload names, the web
   proxy, and ports as a placement rule.
4. **Storage.** The four volume kinds, mounting and exporting, one-node-at-
   a-time export of node-hosted volumes, stop-copy-start migration.
5. **Full web UI.** Workload editing, logs, volumes, secrets, node settings.
6. **Trusted HTTPS** on a domain the user owns (section 12). The web UI, the
   API and the web proxy all use the same certificate.

Trusted HTTPS was planned as a fast follow, straight after the core. The
owner moved it to the end (2026-12-06). The owner then began Workloads
ahead of remote access, with a first slice: a hello-world quadlet run on
every node with Podman, and a Doctor tab that shows which nodes lack the
software workloads need (`2026-12-06-first-workload-and-doctor-design.md`).
That slice also brings creating, editing and removing containers on the
page forward from project 5 (owner, 2026-12-09).

The core is first because everything else reads and writes the store and
goes through the API. Remote access is second because it is small and makes
every later project easier to debug across machines. Workloads precede
storage because a volume cannot be tested without something attached to it.
Projects 3 to 5 each add their own API calls and MCP tools.

## 17. Future list

- Docker as a container engine beside Podman. Homestead is for other
  people's clusters too, and some prefer Docker (owner, 2026-12-09). Podman
  comes first. How a Docker user describes a container (the quadlet,
  translated, or compose files) is settled when Docker is designed.
- MQTT: an embedded broker and a cluster event feed, possibly serving as the
  household broker for home-automation devices.
- TinyGo microcontroller clients (dependent on MQTT).
- Join tokens as a scripted alternative to approving in the UI.
- Sealing each node's private keys in a TPM or the macOS keychain.
- Replacing the CA and re-issuing every certificate. Needed to fully
  retire a removed or stolen leader-eligible machine, which still knows
  the CA key.
- Volume replication to a second node.
- Timed jobs: workloads that run on a clock or in response to an event, then
  exit.
- Virtual machines as a third workload kind:
  - macOS guests on Mac nodes through Apple's virtualization framework.
    Known limits: two running guests per Mac, arm64 only, each guest is a
    large stateful disk image and so is pinned to its node, and the daemon
    needs a signed helper program with Apple's virtualization entitlement.
  - Controlling VirtualBox on Linux nodes.
- A cluster DNS server that the router points to, so names work across
  VLANs and routed subnets.
- A private encrypted network between nodes (a WireGuard mesh, for
  instance) for workload-to-workload traffic.
- Passkey login for the web UI. It needs HTTPS with a certificate the
  browser trusts, which the owned-domain feature provides.
- Resource usage per workload, and long-term usage history (for instance
  an endpoint a Prometheus server can read).
- Using live usage in placement decisions.
- Keeping node clocks in step, NTP-style (owner, 2026-12-03). At minimum,
  each node measures its clock's offset from its peers or the leader, from
  heartbeat round trips, and corrects for it, even if only as a delta it
  applies to its own idea of the time. That keeps a Pi with no
  battery-backed clock from booting far off and being cut out as skewed
  (cluster-core spec §12).
- Updating the daemon automatically (owner, 2026-12-09). Today each node's
  binary is copied in and restarted by hand. The page already shows which
  build each node runs (first-workload spec §6.11), which is what an
  updater would compare against.
- Windows nodes.
- The node list shows each node's operating system (owner, 2026-12-09).
  Nodes report it among their fixed facts, and a node's own page shows it,
  but the list does not.
- Watching battery power (owner, 2026-12-09). Today a node reports only
  whether it has a battery, a fixed fact that keeps laptops from leading
  by default.
  - Each node with a battery would also report, with its live usage,
    whether it runs on battery or mains power, and its charge. The page
    would show both.
  - Later, maybe: a placement rule, so that some workloads do not run on a
    node while it is on battery.

## 18. Decisions and who made them

### Decided by the project owner

- Go daemon; Podman quadlets; plain processes as a second way to run things.
- Podman is driven through systemd and its own interfaces; its Go packages
  are not pulled in (2026-12-03). cgo is allowed.
- Post-quantum cryptography is required (2026-12-03): hybrid ML-KEM key
  exchange on every TLS connection, browsers included; ML-DSA for node
  identity; ECDSA only for the certificate browsers see, from a separate
  web-only CA. Details in the cluster core design, section 4.
- Targets: Raspberry Pi, Linux, macOS. Windows is low priority.
- A leader and a single source of truth are required, so the cluster can
  place workloads independently of any one computer, fail them over, and
  back the web UI.
- Workloads are quadlets and applications. Timed jobs are out of scope.
- On macOS, Linux containers run through Apple's built-in container runtime,
  arm64 only.
- Virtual machines will be a workload kind (macOS guests, and VirtualBox on
  Linux), but all VM work is deferred.
- No voting. The leader is the lowest-ranked live eligible node.
- Rank is built from user priority and machine capability, not a random ID,
  and the user can override it.
- The rank design in section 6, including probation in place of uptime and
  separate settings for leading and for accepting workloads.
- Storage follows workloads; daemons can expose another daemon's storage and
  NFS or SMB shares.
- Workloads wait when their volume's machine is down.
- No lock files on remote storage. What happens when a node is cut off is
  a per-workload failover setting the user chooses.
- The goal is ease of management, not high availability.
- Two failover settings, *stay put* and *move automatically*, with the
  defaults in section 11.
- Workloads have health checks.
- Optional trusted HTTPS through Let's Encrypt on a domain the user owns,
  built last, after the full web UI (owner, 2026-12-06; it was a fast
  follow to the cluster core).
- Automatic leader takeover stays. Data-key rotation was dropped from the
  cluster core (owner, 2026-12-03), replacing the earlier "automatic
  data-key rotation stays".
- Security by certificate signing; the CA key lives in the secrets system.
- A minimal secrets system for now.
- New nodes are approved in the web UI.
- MQTT is deferred to the future list.
- A way to get a shell on a machine.
- An API, and an MCP server.
- The networking design in section 12: `.local` names for workloads and the
  cluster, a built-in web proxy, published ports with no overlay network,
  ports as a placement rule, no outside access, and joining by address.
- The web UI is embedded in the daemon, built as a browser application on
  the public API, with password login. A new cluster is open until its
  first password is set (owner, 2026-12-04), replacing the earlier "password
  login set up through a one-time code"; the one-time code now sets a new
  password, after `homestead reset-password`.
- Each node reports CPU, memory, disk, and where possible GPU usage.
- About an hour of usage history, held in memory, is enough for now.
- The web UI layout in section 13.

### Proposed by the designer, accepted with the document's approval

- Node usage is never written to the store.

- One API with the web UI, command-line tool, and MCP server as its clients.
- API tokens with read, write, and shell scopes.
- Secret values are never returned by the API.
- The MCP server is built into the daemon, not a separate program.
- Node shells run as a per-node configured account and can be switched off
  per node; sessions are logged but their contents are not.
- Shells inside containers as well as on nodes.
- Remote access as its own project, second in the build order.

- Standard Go for the daemon, with TinyGo limited to future device clients.
- No message bus; direct certificate-secured streams between daemons.
- Machines with a battery always take the bottom capability tier.
- The four volume kinds, in particular the migrating kind.
- Driving the operating system's NFS server and client.
- Unattended start: a node needs only its own private key file, which is
  root-only.
- The data key wrapped per node in the store, with no shared key file
  (chosen by the owner on 2026-12-02, replacing the earlier master key
  file).
- Worker nodes hold no store copy and receive only the secrets they need.
- Quadlet file plus one extra section as the workload format.
- The five-project build order.

### Left open for the workloads design

- Health checks are reported by default, restart on failure is opt-in, and
  health never causes a move. These are the designer's proposals.
- Whether a workload can carry a self-contained Containerfile that the
  assigned node builds, or whether only registry images are accepted.

### Left open for the cluster-core design

- How the store is kept on disk and how changes are streamed and replayed.
- How "newest edit" is decided when machine clocks disagree.
- The wire protocol between daemons.
- The exact discovery and naming protocol.
- Heartbeat intervals, failure timeouts, and the probation length.
