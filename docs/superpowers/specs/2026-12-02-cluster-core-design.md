# Homestead cluster core: design

Date: 2026-12-02
Status: approved 2026-12-03
Parent: [architecture design](2026-12-02-homestead-architecture-design.md)

This is project 1 of 5 in the architecture's build order. Read the
architecture document first; this one does not repeat its reasoning.

## 1. Intent

Build the daemon up to the point where machines form a cluster, agree on a
leader, share one source of truth, and can be seen and managed from a
browser. Nothing runs on the cluster yet. Every later project (remote shell,
workloads, storage, full UI) reads and writes the store and goes through the
API built here.

**Done when:** three machines find each other, the user approves them from
the web page, each shows its CPU, memory, disk, and GPU usage, and unplugging
the leader makes another node take over with the same state.

## 2. Scope

### In

- One binary containing the daemon and the command-line tool.
- Installing the daemon as a system service on Linux and macOS.
- Creating a cluster on the first node: data key and CA. The new cluster is
  open until its first admin password is set (owner, 2026-12-04; section
  15, "The open cluster").
- Wrapping the data key per node. The key is never rotated (owner,
  2026-12-03).
- The store: versioned records, on-disk format, merge rule.
- Secrets: encrypted values in the store.
- Discovery on the LAN, joining by address, and the join and approve flow.
- Certificate issue and renewal.
- Heartbeats, membership, rank, probation, and leader selection.
- Replication between leader-eligible nodes and merging after a split.
- The `homestead.local` cluster name.
- Node information: fixed facts and live usage with an hour of history.
- The API: setup, login, sessions, scoped tokens, nodes, secrets.
- A bare web page: setup, login, nodes, approvals, node settings, tokens,
  CA certificate download.
- Command-line commands for all of the above.

### Out (later projects)

- Workloads, volumes, the scheduler, the web proxy, workload names.
- Remote shell and the MCP server. The `shell` token scope exists here but
  nothing uses it yet.
- The activity record.
- Trusted HTTPS on a domain the user owns. It was to be the fast follow
  built straight after this project; the owner moved it last, after the
  full web UI (2026-12-06). The core must not prevent it: which
  certificate the server presents is already chosen by the name the client
  asks for (section 10), so a third case can be added there.
- The full web UI. The bare page uses the final layout's sidebar so the later
  project extends it instead of replacing it.

## 3. Approaches considered

| Approach | Outcome |
|---|---|
| **A. Purpose-built:** per-item versioned records, full-mesh heartbeats, one schema-defined API on one port. | **Chosen by the owner.** It matches the architecture's deliberate choices (no voting, merge after a split, one certificate system). |
| **B. HashiCorp `memberlist`** for membership and state gossip, with a separate HTTP API. | Rejected. It brings its own transport and shared-key encryption, has no notion of a leader's ordered stream, and is built for a scale a house never reaches. |
| **C. An ordered change log** replayed by followers, Raft-style without votes. | Rejected. After a split there are two diverged logs, and merging logs is harder than merging items. |
| **D. An off-the-shelf replicated database** (etcd, rqlite, embedded NATS). | Rejected. All need a majority of nodes up, which the architecture rules out. |

## 4. Technology

Decided by the owner: Go, approach A.

Decided by the owner (2026-12-03): **post-quantum cryptography is
required.**

- **Key exchange.** Every TLS connection, node-to-node and browser alike,
  must use TLS 1.3 with a hybrid ML-KEM key exchange. A client that offers
  none is refused.
- **Node identity.** The node identity uses ML-DSA signatures: the cluster
  CA, node certificates, and the certificates the command-line tool sees.
- **Browsers.** Browsers cannot verify ML-DSA certificates today. So
  browsers are shown an ECDSA certificate from a separate, web-only CA, and
  for that one path signatures stay classical.
- **The data key.** It is wrapped for each node with a hybrid ML-KEM key
  encapsulation.
- **Already post-quantum.** The 256-bit symmetric encryption, SHA-256 and
  Argon2id need no change.

Designer's calls:

| Area | Choice | Reason |
|---|---|---|
| API definition | Protobuf schema served with Connect (`connectrpc.com/connect/v2`), code generated with `buf` | One schema generates the Go node-to-node code, the TypeScript UI client, and the CLI client. The same endpoints accept plain JSON for `curl` and scripts. |
| Embedded database | bbolt (`go.etcd.io/bbolt`) | Pure Go, one file, atomic writes, small. |
| Node identity and certificates | ML-DSA-65 (FIPS 204), Go's `crypto/mldsa`, for the cluster CA and node certificates | Post-quantum signatures (owner's requirement). Go's `crypto/x509` and `crypto/tls` create, verify, and negotiate ML-DSA certificates. ML-DSA-65 is the middle security level. |
| Browser certificates | ECDSA P-256, signed by a separate web-only CA | Browsers cannot verify ML-DSA certificates, and do not accept Ed25519 ones. This CA signs nothing but the certificate a browser sees. |
| Key exchange | TLS 1.3 only, with the hybrid ML-KEM groups Go offers (`X25519MLKEM768` first, then `SecP256r1MLKEM768`, `SecP384r1MLKEM1024`) and no classical-only group, on every connection | Post-quantum key exchange (owner's requirement), so recorded traffic cannot be decrypted later. Current Chrome, Edge, Firefox, and Safari 26 or later offer `X25519MLKEM768`. |
| Secret encryption | XChaCha20-Poly1305 (`golang.org/x/crypto`) | Random nonces are safe at this nonce size. A 256-bit key is already post-quantum. |
| Key wrapping | HPKE (RFC 9180) with the hybrid KEM `hpke.MLKEM768X25519()`, HKDF-SHA256, ChaCha20-Poly1305, using a separate key pair per node | A standard construction for encrypting to a public key, post-quantum (owner's requirement). The stored, replicated wraps are exactly what an attacker would record now and break later. A separate pair avoids using the certificate key for two purposes. |
| Password hashing | Argon2id | Current standard slow hash. |
| System metrics | gopsutil v4 | Covers Linux and macOS without cgo. |
| Web UI | Svelte 5, TypeScript, Vite, `@connectrpc/connect-web`, embedded with `go:embed` | Light, and uses the generated client. |
| mDNS | A pure-Go library chosen by the builder (candidates: `libp2p/zeroconf`, `brutella/dnssd`) | See risk 1 in section 17. |

cgo is allowed (owner, 2026-12-03). The designer's first draft forbade it;
the owner never made that call and lifted it. The core as designed needs no
C library, so the binary still cross-compiles from one machine for
linux/arm64, linux/amd64, and darwin/arm64 with `CGO_ENABLED=0`. A
dependency that needs cgo is welcome when it is the better choice, but it
changes how the binary is cross-built and tested on the Linux boards, so
adding one is a visible decision, never a silent one.

## 5. The binary and its commands

One binary, `homestead`. The daemon is the `homestead daemon` subcommand, run
by the system service. Every other subcommand is a client.

**Local commands** talk to the daemon on the same machine over a Unix socket
that only root can open. They need no login.

| Command | Does |
|---|---|
| `homestead install` | Registers and starts the system service (a systemd unit on Linux, a launchd daemon on macOS). Creates the data directory. |
| `homestead uninstall` | Stops and removes the service. Leaves the data directory. |
| `homestead init` | Creates a new cluster on this node. It prints no setup code: the cluster is open until an admin password is set on the web page (owner, 2026-12-04; section 15, "The open cluster"). |
| `homestead join [address]` | Finds a cluster (or uses the address), asks to join, prints the short code, and waits for approval. If more than one cluster is found, lists them and exits; the user re-runs with an address. |
| `homestead leave` | Takes this node out of its cluster (section 12, "Leaving and removal"). The node returns to the uninitialized state. |
| `homestead status` | Prints this node's state, role, current leader, and peers. |
| `homestead reset-password` | On a leader-eligible node only: prints a new setup code that allows setting a new admin password. |

**Remote commands** use the API with a token.

| Command | Does |
|---|---|
| `homestead login <url>` | Verifies the cluster (below), asks for the admin password, creates a write-scoped API token named after this machine, and saves it in the user's config directory. |
| `homestead nodes` | Lists nodes with role, state, and usage. |
| `homestead node approve <id> [--priority ...]`, `reject`, `remove`, `set` | Manage nodes. |
| `homestead secret set <name>`, `list`, `rm` | Manage secrets. `set` reads the value from standard input. |
| `homestead token create <name> --scope ...`, `list`, `revoke` | Manage API tokens. |

**How the command-line tool trusts the cluster.** The cluster's certificates
are signed by its own CA, which no computer trusts by default. The tool
never skips verification.

- On `homestead login`, the tool fetches the CA certificate, shows its
  fingerprint, and asks the user to confirm it. The same fingerprint is
  shown on the web page's Settings screen and by `homestead status` on any
  member. Only after confirmation does it ask for the password.
- `--ca-fingerprint <value>` supplies the fingerprint up front for scripted
  use and skips the question. A mismatch is an error.
- The confirmed CA certificate is saved with the token, and every later
  command verifies the server against it.

### Daemon states

1. **Uninitialized:** has no identity and no cluster. Serves only the local
   socket.
2. **Joining:** has asked to join and is waiting for approval.
3. **Member:** holds a certificate and takes part in the cluster.

## 6. Files on disk

Data directory: `/var/lib/homestead` on Linux, `/Library/Application
Support/Homestead` on macOS, overridable with `--data-dir`. Owned by root,
mode 0700.

| File | Held by | Contents |
|---|---|---|
| `node.json` | joining nodes and members | UUID, name, and a cached copy of this node's own settings (priority) so the node knows its rank before it reaches anyone. |
| `node.key` | joining nodes and members | The node's three private keys: one for its node certificate, one for its web certificate, and one for unwrapping the data key. Never leaves the machine. |
| `node.crt`, `ca.crt` | members | The node's certificate and the cluster CA certificate. |
| `web.crt`, `web-ca.crt` | members | The node's web certificate and the web CA certificate. |
| `peers.json` | members | The last known address of each peer, which every member saves to reconnect after a restart. |
| `members.json` | workers | A cached copy of the member list, which a worker receives from the leader. |
| `store.db` | leader-eligible nodes | The store. |

The daemon refuses to start, with an error naming the file, if a key file is
readable by anyone other than root.

## 7. Store

### Records

The store is a set of records. Each record has:

- `kind` and `id`: together, its identity.
- `value`: the protobuf-encoded content.
- `stamp`: its version (below).
- `deleted`: a flag. A deleted record keeps its identity and stamp and loses
  its value.

Kinds in the core:

| Kind | One record per | Notes |
|---|---|---|
| `node` | node | UUID, display name, hostname (which its certificates name), its three public keys, state (`pending`, `approved`, `removed`), priority, fixed facts. |
| `secret` | secret | Name in the clear, value encrypted, id of the data key used. A `system` flag marks internal ones. |
| `keywrap` | data key and leader-eligible node | The data key wrapped for that node. |
| `token` | API token | Name, scope, SHA-256 of the token, created time. |
| `session` | browser session | SHA-256 of the session id, expiry. |
| `setting` | cluster setting | Probation length, the data key's id, and similar. |

Live status and usage are not records.

### Version stamps

A stamp is a hybrid logical clock value: `(wall-clock milliseconds, counter,
node UUID)`, compared left to right.

- When a node stamps a write, the stamp is later than both its own wall clock
  and every stamp it has seen.
- A node whose clock is behind still produces stamps that order correctly,
  because it has seen later ones.
- A node whose clock is far ahead would win every merge forever. So a node
  refuses any incoming stamp more than 10 minutes ahead of its own wall
  clock. It rejects the whole merge or stream and treats the peer as
  skewed (section 12, "Clock skew"). It does not skip the record and
  continue. Skew is normally caught earlier, from heartbeats; this check is
  the backstop.

### Merge rule

Given two versions of the same record, keep the one with the later stamp.
Two exceptions:

- **Removal is permanent.** A `node` record in state `removed` beats any
  other version of that record regardless of stamps. A removed machine can
  only come back by joining again as a new node. This stops a merge after a
  split from restoring access to a machine the user removed.
- **Deletions are kept.** A deleted record stays in the store as a marker so
  a merge cannot bring it back. Markers are never purged in the core; the
  store is small enough that this costs nothing.

The merge must be commutative, associative, and idempotent: any two nodes
that have seen the same set of records hold identical stores, whatever order
they arrived in.

### Writes

- Only the leader accepts writes. It stamps the record, writes it to
  `store.db`, and then answers the caller.
- The write is acknowledged once it is on the leader's disk. It is not held
  until other nodes have it. If the leader dies in the instant between
  writing and replicating, the change reappears when that machine returns
  and merges. This is accepted.
- If no leader is known, a write fails with an error saying so.

## 8. Secrets

### Encrypting values

- Each secret value is encrypted with a **data key**: 32 random bytes, used
  with XChaCha20-Poly1305 and a fresh random nonce per write.
- The secret's name and the data key's id are bound in as associated data,
  so a ciphertext stored under another name fails to decrypt.
- Each secret record names the id of the data key that encrypted it.
- System secrets in the core: the CA private key, the admin password hash,
  and the hash of the current setup code.
- The API can set, delete, and list names. No API call returns a value.
- Leader-eligible nodes decrypt in memory when they need a value (the leader
  needs the CA key to sign).

### Where the data key lives

There is no key file shared between machines. The data key is kept in the
store, wrapped separately for each leader-eligible node.

- Every node has a second key pair used only for unwrapping (hybrid
  ML-KEM-768 + X25519, section 4). It is
  created with the node's identity, its private half lives in `node.key`
  beside the node's certificate key, and its public half is in the node's
  record.
- For each data key and each leader-eligible node there is one `keywrap`
  record: the data key encrypted to that node's wrapping public key with
  HPKE (RFC 9180). The cluster fingerprint, the data key's id, and the
  node's UUID are bound in, so a wrap cannot be replayed for another node,
  key, or cluster.
- A node obtains the data key by unwrapping its own record. The only secret
  file on any machine is its own `node.key`, which is unique to that
  machine and never copied anywhere.
- A data key is identified by a random id. A `setting` record names the
  cluster's data key; secret records and wraps carry the same id.

`homestead init` creates the two CAs (section 9), then creates the first
data key and wraps it for the first node, binding the cluster CA's
fingerprint into the wrap. Then it stores both CA keys as secrets.

### Keeping wraps consistent

There is one data key per cluster. `homestead init` creates it, and it is
never replaced.

The leader runs one repeating housekeeping task. It is the only mechanism
that writes or deletes wraps; promotion, demotion, and removal all rely on
it.

1. Every leader-eligible node in the store has a wrap of the data key. If
   one is missing, the leader writes it.
2. Wraps belonging to nodes that are no longer leader-eligible are deleted.

A node whose own wrap does not unwrap logs the error and reports the key as
unavailable in its status. It keeps running. It cannot open secrets until
it has a wrap it can unwrap.

### No rotation

The data key is not rotated (owner, 2026-12-03).
- A machine that is removed or demoted loses its wrap, and it no longer
  receives the store.
- It still knows the data key. So it could decrypt any copy of the store it
  already holds or obtains some other way.
- The user should change the secret values such a machine could read. The
  remove dialog says so.

The CA keys are not replaced either. See section 9 for why a leaked CA key
cannot be used to impersonate a node.

## 9. Identity, certificates, and trust

- **Node identity:** a UUID and an ML-DSA-65 key pair, created fresh by
  every `homestead init` and every `homestead join`. A machine that leaves
  or is removed and later joins again is a new node with a new UUID. An
  identity is never reused.
- **Cluster identity:** the SHA-256 fingerprint of the cluster CA
  certificate.
- **Cluster CA:** a self-signed ML-DSA-65 root valid for 10 years, created
  by `homestead init`. Its private key is a system secret. It is the only
  CA that nodes and the command-line tool trust.
- **Web CA:** a self-signed ECDSA P-256 root valid for 10 years, created by
  `homestead init` beside the cluster CA. Its private key is a system
  secret. It signs only the web certificates below, and nothing ever trusts
  it for node identity. A user who wants no browser warning installs this
  CA's certificate on their devices.
- **Node certificates:** signed by the cluster CA, valid 30 days, usable as
  both server and client certificates. The subject carries the node UUID.
  The DNS names are the machine's hostname, `<hostname>.local`, and
  `homestead.local`. No IP addresses.
- **Web certificates:** one per node, for browsers only. Each has its own
  ECDSA P-256 key, kept in `node.key` beside the node's other keys. It is
  signed by the web CA, valid 30 days, with the same DNS names, and usable
  only as a server certificate.
- **Renewal:** a node asks the leader for new certificates, both together,
  when two thirds of the lifetime has passed, and again whenever its
  hostname changes.
- **Renewal after expiry:** a machine that was off for more than 30 days
  holds an expired certificate. The renewal call, and only that call,
  accepts an expired certificate from a node that is still an approved
  member and proves it holds the matching key. The member list, not the
  expiry date, is what decides access.
- **Clocks at boot:** a machine with no battery-backed clock can start with
  the wrong time, which makes valid certificates look invalid. The daemon
  retries, and `homestead status` reports the certificate-time error
  plainly.

### What a node checks about a peer

For every node-to-node connection, both ends check:

1. The certificate chains to the cluster CA.
2. The certificate is within its validity period (except on the renewal
   call).
3. The UUID in the certificate belongs to a node whose state is `approved`
   in the member list.
4. The public key in the certificate is the one recorded for that UUID in
   the member list. A node keeps the same key across renewals.

Check 4 means the CA key alone is not enough to pass as a member. Someone
who obtained the CA key could sign a certificate carrying any UUID, but not
one carrying a member's public key that they can also prove possession of.

Hostnames and addresses are not checked between nodes. Every member holds
the member list: leader-eligible nodes have it in the store, and worker
nodes receive a copy from the leader and cache it in `members.json`.

## 10. Network

### One port

Each daemon listens on one TCP port, 7443 by default, for everything:
node-to-node calls, the API, and the web page. The web page is at
`https://homestead.local:7443`. Port 443 is left alone until the web proxy
is designed in the workloads project.

### Two kinds of client on one port

Browsers have no client certificate; nodes must present one. The server
tells them apart by the server name in the TLS handshake:

- Nodes connect using the fixed name `node.homestead.internal`. For that
  name the server demands a client certificate and applies the checks in
  section 9.
- Homestead's own programs that are not acting as a node connect using
  the fixed name `tool.homestead.internal`. Those programs are the
  command-line tool and a machine running the join exchange. For that
  name the server shows the node's ML-DSA certificate and requests no
  client certificate. The command-line tool accepts only a node
  certificate from the cluster CA.
- Any other name gets an ordinary HTTPS connection with no certificate
  request, so browsers never show a certificate prompt. The server shows
  the node's ECDSA web certificate. That covers browsers, `curl`, and any
  other HTTPS client; they trust the web CA.
- The server decides by the name, not by the signature algorithms a
  client offers. A browser or `curl` that learns to verify ML-DSA must
  keep seeing the certificate its user already trusts. OpenSSL 4.1's
  `curl` already offers ML-DSA, and choosing by algorithm would have shown
  it a certificate from a CA it does not trust. (Designer's call,
  2026-12-03, after the PQ2 build showed this.)

Both kinds of connection are TLS 1.3 with a hybrid ML-KEM key exchange
only (section 4).

- A client that offers no ML-KEM group is refused at the handshake.
- A TLS alert cannot carry an explanation, so the client sees only a
  handshake failure.
- The daemon logs the client's address and the reason, at most once per
  address per hour.
- `homestead status` and the docs name the browser versions that work.

Node-only calls are refused unless they arrived on a connection of the
first kind.

### Discovery

- Members announce a DNS-SD service, `_homestead._tcp`, carrying the cluster
  fingerprint, node UUID, and port.
- A node announces itself, and as leader claims `homestead.local`, only at
  an address its port listens on. With `--listen` naming no host, or an
  unspecified one (`:7443`, the default), that is the machine's address on
  the LAN; with a specific IP, that IP. A node that listens on loopback only
  is reached by nothing on the LAN: it announces nothing and claims no name,
  says so once at Info, and still browses. `--listen` takes an IPv4 address
  or no host, as discovery announces by mDNS on IPv4 only. A hostname is
  refused at start, and never resolved. So is an IPv6 address, a zoned
  link-local one included, except loopback (`[::1]`) and the unspecified
  `[::]`, which is the same as no host; an IPv4-mapped address counts as
  IPv4. (Task 18d, 2026-12-05, after the end-to-end test found nodes
  listening on 127.0.0.1 announcing the Mac's LAN address, where nothing
  listened.)
- Members browse for the same service and connect to any peer with a
  matching fingerprint. Discovery is only a hint; the checks in section 9
  decide trust.
- Every heartbeat, and every heartbeat reply, includes the sender's list of
  known peers and their addresses. This is how a node on another subnet,
  which joined by address and cannot see announcements, learns about the
  rest of the cluster. Every member caches the last address of each peer in
  `peers.json` to reconnect after a restart.
- A node that is called with a heartbeat records the caller's address as the
  call's remote IP with the port the heartbeat carries (section 12), before
  it counts the caller as connected. The address is a hint like any other:
  it does not replace a known address that this node's own calls still
  reach. This is how a cluster forms with no discovery at all. A node that
  joined through a member knows only that member's address, and at first
  only calls out; without this, no member would ever call it back, none
  could merge with it, and no node could become eligible to lead.
  (Controller's ruling, 2026-12-04, after three Pi boards were left with no
  leader once a node joined through a member that did not lead.)
- Homestead resolves a host name in `.local` itself, by mDNS, on every OS,
  wherever it dials one: `homestead login`'s URL, the saved login,
  `homestead join`'s address, and a member's address that a join saves. It
  asks the LAN a one-shot question for the name's IPv4 address, from the
  machine's LAN address, and dials the first address that answers. A
  question goes unanswered after a second, and is asked again, up to three
  times in all, since multicast on Wi-Fi drops packets; if no host answers
  any, the dial fails, naming the name and how many questions went
  unanswered. No `.local` name goes to the system's resolver: Go's own,
  which a binary built without cgo runs on Linux, asks the DNS server, which
  knows none. Other names resolve as before. Resolution changes only the
  address dialed; every TLS check stays the same. (Task 18e, 2026-12-05,
  after the real-machine checklist found `.local` names unresolved on
  Linux.)

### The cluster name

The leader announces `homestead.local` as an address record pointing at
itself. One machine owns the name at a time: it is an ordinary unique mDNS
record, announced with `brutella/dnssd`. The leader holds the name itself,
or no name at all: it never keeps a renamed claim such as
`homestead-2.local`, which nobody would type.

- The first leader to hold the name keeps it while it leads. mDNS alone
  does not: `brutella/dnssd` gives a contested name to the higher address
  and renames the other claim without saying so. So before it claims the
  name, the leader asks the LAN who answers for it, with a one-shot mDNS
  query, and it keeps asking while it holds the name.
- A leader that finds another host answering for the name does not claim
  it. It logs once at Warn, naming that host's address, and asks again
  every heartbeat interval.
- It claims the name once 15 questions in a row (`nameFreeQuestions`), one
  each heartbeat interval, find no other host: 30 seconds
  (`nameFreeAfter`) after the last answer. Wi-Fi drops multicast, so one
  lost answer must not let a leader take a name another leader holds. A
  question that fails changes nothing: the leader logs it once at Warn and
  asks again at the next interval.
- A leader whose claim is renamed anyway, or that hears another host
  answer from a higher address, withdraws its claim, logs it at Warn, and
  waits for the name to come free as above. It checks its claim every
  `nameFreeAfter`.
- When leadership changes, the old leader stops announcing within one
  heartbeat interval. The new one asks first `claimDelay` (two heartbeat
  intervals) after it begins to lead, and claims the name at the 15th
  question in a row that finds it free: `claimDelay` plus 14 heartbeat
  intervals, 4 + 28 = 32 seconds after it begins to lead.
- During a network split with two leaders, the leader that held the name
  keeps it and the other leads without a name. The same holds for a second
  cluster on the LAN. Every node is always reachable at its own hostname,
  for example `https://nuc-office.local:7443`.
- The web page lists every node's own address so the user can reach a
  particular node directly.
- The library does not notice when the machine's address changes on macOS,
  so the daemon re-registers the name when its address changes.

A shared record that several machines could answer was the first design. No
pure-Go mDNS library supports it (risk check 1, 2026-12-03), and the owner
chose the unique record over writing a responder. This settles the open
question in the architecture document.

## 11. Joining

### Steps

1. The user runs `homestead join` on the new machine. The daemon creates a
   new identity.
2. The new node finds a member by discovery or uses the given address. If
   that member is not the leader, it relays the exchange to the leader.
3. The two sides run the short-code exchange (below). The new node prints a
   six-digit code.
4. The leader writes a `node` record in state `pending`, holding the new
   node's public key, name, fixed facts, and the same code.
5. The web page shows the pending node with its code. The user compares the
   codes and approves, choosing the node's priority, or rejects.
6. On approval the leader signs the node's certificate and web certificate
   and sets the record to `approved`. The waiting node receives both
   certificates and becomes a member.
7. On rejection the record is deleted and the new node is told.

A pending record that is neither approved nor rejected within one hour is
deleted.

- Rejection and expiry are the only reasons to delete a node record. The
  leader refuses to delete one in any other state. A node that finds its own
  record missing logs the error, reports it, and keeps running outside the
  cluster.
- Anyone on the network can start the exchange, so the leader bounds it: at
  most 16 exchanges at once, each forgotten if not completed within 5
  minutes, and at most 16 pending records. Past a limit the call fails with
  an error naming it. (Designer's call, 2026-12-03.)
- Sizes are bounded too, since anything a joining machine sends ends up in
  a record that every leader-eligible node stores and sends to peers:
  - a join call is at most 64 KiB;
  - a node record is at most 16 KiB once encoded;
  - a display name is at most 64 bytes of UTF-8 with no control
    characters.
  (Designer's call, 2026-12-03, after the Task 14a review.)
- A joining machine that missed the approval answer asks again and gets its
  certificates. The request is signed with the machine's own key, so
  answering it again grants nothing that member does not already hold.
- The deletion left by a rejected or expired join is kept for good. It is
  how the leader knows that machine ID was rejected, and why it never
  accepts that ID again. Anything that later clears old deletions must keep
  these.

### The short-code exchange

The new node has no way to verify the cluster before joining, and the
cluster has no way to verify the node. The code closes that gap: if someone
on the network sits between them and substitutes their own keys, the two
codes differ and the user sees it.

A six-digit code is only safe if neither side can choose its inputs after
seeing the other's. So the exchange is commit-then-reveal, the same pattern
as Bluetooth numeric comparison:

1. The new node sends its public key and a commitment: a hash of a random
   value it has not yet revealed.
2. The leader replies with the cluster CA and web CA certificates and its
   own random value.
3. The new node reveals its random value. The leader checks it against the
   commitment.
4. Both sides compute the code from a hash of the new node's public keys,
   both CA fingerprints, and both random values.

After the exchange, the new node trusts only the CA certificates it received
in step 2 for the rest of the join. The code covers the web CA too, so an
attacker in the middle cannot hand the new node a web CA of their own.

### Default priority

The approve dialog offers four priorities: `prefer`, `normal`, `avoid`, and
`never`. The default is `never` for a machine with a battery, because a
leader-eligible node holds the full store and can decrypt it, and a laptop
leaves the house. Otherwise the default is `normal`.

## 12. Membership and leader selection

### Heartbeats

- Every member opens a connection to every other member and sends a
  heartbeat every 2 seconds. Two nodes count as connected if heartbeats
  arrive in at least one direction.
- A peer is considered down when nothing has arrived from it for 10 seconds.
- A heartbeat carries:
  - the sender's UUID and capability tier;
  - whether the sender is currently eligible, and which node it believes
    is leader;
  - the sender's wall-clock time;
  - whether the sender is re-syncing after a clock that ran ahead ("Clock
    skew"): its peers treat it as skewed until it no longer says so;
  - the connected peers the sender counts as skewed now;
  - the sender's latest usage sample;
  - the sender's peer list, with their addresses;
  - the port the sender's node port listens on, from which the receiver of
    a heartbeat that called in records where to call the sender back
    (section 10).
- A heartbeat never carries the sender's priority. Each node reads a peer's
  priority from its own member list (see "Rank").

### Rank

`(priority, capability tier, UUID)`, lowest first.

- **Priority:** `prefer` = 1, `normal` = 2, `avoid` = 3. A node set to
  `never` is a worker and has no rank.
  - The user chooses each node's priority, and it is kept in the node's
    record.
  - Every node takes a peer's priority, and so whether the peer is ranked at
    all, from its own member list: the store on a leader-eligible node, the
    cached copy on a worker.
  - A node never takes a peer's priority from what the peer says about
    itself. Otherwise a worker could claim a priority and be chosen as
    leader, or be sent the store. (Designer's call, 2026-12-03.)
- **Capability tier,** computed at daemon start:

  | Tier | Condition |
  |---|---|
  | 4 | The machine has a battery. |
  | 1 | No battery, at least 8 cores, at least 16 GB memory, and the default route is on a wired interface. |
  | 2 | No battery, at least 4 cores, and at least 4 GB memory. |
  | 3 | Everything else. |

  The thresholds are constants in one place and are starting values.

### Eligibility and probation

A node becomes eligible to lead when all of these hold:

- Its priority is not `never`.
- The daemon has been running for the probation period (60 seconds by
  default, a cluster setting).
- It has completed a store merge with every leader-eligible peer it is
  connected to, not counting skewed peers.
- It is not waiting to re-sync after a clock correction ("Clock skew").
- It holds the data key: its own wrap unwraps (section 8). Only the leader
  writes wraps and opens the CA key, so a leader without the key could
  neither sign certificates nor give the key to anyone, and nothing could
  repair that. A promoted node therefore waits for its wrap.

One exemption: the node that runs `homestead init` is eligible at once,
since there is nothing to sync with.

The merge condition gates only a node's becoming eligible. A node that is
eligible stays eligible while it merges with a peer that connects later: a
node that joins, a worker just promoted, or a peer that comes back.
- The leader keeps leading, and taking writes, meanwhile. The merge rule
  resolves what the two hold.
- So a join, or a peer's return, unseats no leader. What does still unseat
  one is unchanged: a better-ranked node that finishes probation takes over;
  a better-ranked eligible peer, as when a split heals, makes the
  worse-ranked leader stop ("Choosing the leader"); and priority `never`, or
  removal, ends the leader's eligibility ("Role changes", "Leaving and
  removal").
- Every other condition must hold all along. A node that stops being
  eligible becomes eligible again only once all of them hold, the merge
  condition included.
(Designer's call, 2026-12-05, after the real-machine checklist found that
each join of a leader-eligible node unseated the leader.)

### Choosing the leader

Each node independently picks the lowest-ranked node among itself (if
eligible) and the connected peers that say they are eligible.

- If that is itself, it acts as leader.
- Otherwise it sends writes to that node.
- If there is none, there is no leader, and writes fail with an error
  saying so. Reads still work on leader-eligible nodes.

A better-ranked node that finishes probation takes over from the current
leader. The current leader sees a lower-ranked eligible peer in its
heartbeats and stops acting as leader.

A node that stops leading merges once more with each of its store peers.
- Its live stream to followers ends as soon as it stops leading.
- A write can be what moves leadership, for example a priority change.
  Without that last merge, such a write would never reach the other nodes,
  so no node would know it should lead.
- With it, every write the old leader made reaches its peers.
(Designer's call, 2026-12-03, after Task 12 showed the stall.)

Nodes can disagree during a partial network failure. That is the accepted
two-leader case, and the merge rule resolves it.

### Clock skew

Two nodes whose clocks differ by more than 10 minutes cannot safely share
records, and neither can tell which of them is wrong.

- **Detection.** Each node compares the wall-clock time in a peer's
  heartbeat with its own. A difference of more than 10 minutes marks that
  pair as skewed. Both sides see it, since both receive heartbeats.
- **Effect.** A skewed pair behaves as if the network between the two were
  cut, for store and leader purposes only: neither merges with or
  replicates to the other, neither counts the other as a leader candidate,
  and neither waits on the other to become eligible. Heartbeats continue,
  so the skew is noticed as soon as it ends. The rest of the cluster
  carries on. A machine that boots with a wrong clock therefore never
  blocks the others from electing a leader.
- **Visibility.** The web page and `homestead status` show which pairs are
  skewed and each node's reported time.
- **When it ends.** The pair merges as two sides do after a network split.
- **A clock that was ahead.** A node whose clock ran ahead may have written
  records stamped in the future. It can tell: its own latest stamp is more
  than 10 minutes ahead of its own corrected wall clock. Those records
  would win every merge and be refused by every peer. So when such a node
  is connected to a leader-eligible peer that is not in that condition, it
  discards its store, takes a fresh copy from that peer, and restarts
  probation. Writes it made while its clock was wrong are lost, and the
  daemon logs each discarded record's kind and id. A node with no such
  peer keeps its store and carries on, since nobody is there to disagree.

### Role changes

- **Worker to leader-eligible** (priority changed from `never`): the
  stored priority change starts the leader's housekeeping (section 8), which
  writes the node's wrap of the data key. The node creates its store,
  merges with its peers, unwraps the data key from its own record, and
  starts probation. No key is sent to it directly.
- **Leader-eligible to worker:** the node deletes `store.db`, subject to
  the two rules below, and housekeeping deletes its wrap (section 8).

Two rules protect the store when a leader-eligible node is demoted, removed,
or leaves:

- **The last leader-eligible node cannot be demoted or removed.** The call
  fails with an error saying so. Doing it would destroy the CA key and the
  whole store.
- **A leader hands off before it goes.** If the node being demoted or
  removed is the current leader, all of this has 30 seconds:
  1. It brings one other leader-eligible node up to date. That node must
     already hold its wrap of the data key (section 8). A node that was
     just promoted or approved does not count until housekeeping has
     written its wrap. If no such node can be brought up to date in time,
     the call fails and nothing changes.
  2. It writes the change, which ends its own eligibility.
  3. It waits until that node confirms it holds the change.
  4. Only then does it delete its files.

  If the confirmation in step 3 does not come in time, the call reports
  that the change is written but not yet confirmed. The node keeps its
  files and keeps trying, and deletes them only once a peer confirms.
  (The change cannot be taken back after step 2: a node that has given up
  leading cannot write the undo. Designer's call, 2026-12-03.)

- **A node demoted from the other side of a split** may hold writes that
  no store peer has. This happens when it led its own side. Once it is a
  worker, no peer accepts records from it, so those writes are lost.
  - Before it deletes `store.db`, it logs the kind and ID of every record
    it wrote that no store peer is known to hold, as the clock-ahead
    discard does.
  - Accepting records from a node set to `never` would let a node the user
    trusts less write to the store. So the loss is logged, not prevented.
    (Designer's call, 2026-12-04.)

### Leaving and removal

- **Removal from the web page or API.** The node's record becomes
  `removed`. Every peer drops its connection to that node at the next
  heartbeat check and refuses new ones with a specific "removed" error.
- **How a removed node finds out.** When a peer with a valid member
  certificate refuses it with the "removed" error, the daemon deletes its
  certificate, store, and identity, and returns to the uninitialized
  state.
- **`homestead leave`.** The node asks the leader to mark it `removed`,
  under the same two rules as above, then deletes its certificate, store,
  and identity. From the moment it asks, it stops replicating, following
  the member list, and asking peers for its own record: the refusals that
  come as its peers take in its removal are what it asked for, not
  failures. A node that left logs its end at Info; one that another node
  removed logs it at Warn.
  - If the cluster cannot be reached, the command fails. `--force` makes it
    delete the local files anyway and prints a reminder to remove the node
    from the web page, where it will show as offline until then.
  - On the last leader-eligible node, the command fails unless given
    `--destroy-cluster`, which deletes the cluster for good.
- **What removal does and does not do for a leader-eligible machine.**
  - Its wrap is deleted, and it no longer receives the store. It still
    knows the data key, so it could decrypt a copy of the store obtained
    some other way (section 8).
  - It cannot rejoin or impersonate another node, even though it knows the
    CA key, because nodes check each other's public keys against the
    member list (section 9).
  - It still knows every secret value it could read before removal. The
    user should change those.
  - It still knows the CA key, so it could present a certificate that the
    user's browsers accept for `homestead.local` and capture the admin
    password, if it is on the same network. Closing that needs a new CA,
    which the core does not provide.
  - The remove dialog states the last two points when the node is
    leader-eligible.

## 13. Replication

Two mechanisms, both between leader-eligible nodes only.

- **Merge on connect.** Whenever two leader-eligible nodes connect, or
  reconnect, they exchange a digest: the kind, id, and stamp of every record
  they hold. Each then sends the other every record for which it has the
  later version. The store is small (hundreds of records), so the whole
  digest is exchanged each time. This one mechanism covers a new node's
  first sync, a restarted node catching up, and two sides rejoining after a
  split.
- **Live stream.** The leader sends each record it writes to every connected
  leader-eligible node, which applies the merge rule to it.

Worker nodes receive only the member list and their own node record.

Both ends check the other.
- A node sends store records to a peer, or applies records from one, only
  if its own store shows that peer as an approved member whose priority is
  not `never`.
- It checks this before every batch, so a follower stops by itself once
  its store says its leader was removed.
- A node whose store does not yet hold a peer's record cannot merge with
  it. So a newly approved leader-eligible node first receives the node
  records with its approval, then merges.
- A batch from a peer is applied all or nothing.

## 14. Node information

- **Fixed facts,** read at daemon start and stored in the node's record:
  operating system and version, CPU model, core count, architecture, total
  memory, disks and sizes, GPU model, whether there is a battery, and
  whether the default route is wired. A disk whose size cannot be read is
  left out of the facts, and logged; it never stops the daemon starting.
- **Live usage,** sampled every 5 seconds: CPU percent, memory used, space
  used per disk, GPU percent, and GPU memory used. A disk or GPU that a
  sample cannot read is reported unavailable, and the rest of the sample
  carries on. The failure is logged when it starts, when it changes, and
  when the part is read again; never at every sample.
- **GPU sources in the core:**

  | Platform | Source |
  |---|---|
  | Linux, Nvidia | `nvidia-smi` |
  | Linux, AMD | the kernel's sysfs usage files |
  | macOS, Apple silicon | the graphics driver's performance statistics, read with `ioreg` |
  | Anything else | reported as unavailable |

  "Unavailable" is a distinct value in the API, for the GPU and for each
  disk. It is never zero.
- **History:** each node keeps the last hour of samples for every peer, in
  memory, taken from heartbeats. Whichever node serves the web page
  therefore already has the history. It is lost on restart.

## 15. API

Defined in protobuf, served with Connect on the single port. Every call is
available as JSON over HTTPS.

### Who can call what

| Caller | Proves it with | Can do |
|---|---|---|
| Node | Client certificate (section 10) | Node-only calls. |
| Browser | Session cookie | Everything the public API offers. |
| Script or CLI | API token in an `Authorization` header | What the token's scope allows. |
| Anyone | Nothing | Setup status, setting the first admin password, setting a new one with a setup code, logging in, and the join exchange. While the cluster is open, every public call but one (below). |

**The open cluster.** A new cluster has no admin password, and until one is
set it is open. (Owner's decision, 2026-12-04: "passwords make testing
difficult; support unauthenticated with a red banner across the top that
says set password". It replaces the first design, in which `homestead init`
printed a setup code and the web page stayed closed until setup was
completed with it.)
- While it is open, every public call is allowed with no credential, and the
  web page says so in a red banner across the top. Anyone who can reach a
  node's port can do what the admin can: approve, reject, remove and change
  nodes; set and delete secrets; list nodes, tokens and secret names; revoke
  tokens.
- The one call refused while it is open is creating an API token, as a
  failed precondition saying to set a password first. Every call is allowed
  then, so a token would guard nothing, and setting the first password
  revokes no token, so one made while the cluster is open would outlive it.
  A session needs a login, which needs a password, so none can be made
  either. (Ruling of the final review's fixes, 2026-12-05.)
- Setting the first password needs no code: until it is set, a code would
  guard nothing that is not open already. It closes the cluster: from then
  on, each call needs what this table says. Since no credential can be made
  while the cluster is open, none made then outlives it. What was done while
  it was open stays done, as nodes approved and secrets set.
- Each node decides from its own store whether a password is set. A
  leader-eligible node whose store has not yet merged the password, because
  it was off or split away when it was set, still treats the cluster as open
  until it merges. Meanwhile it answers reads with no credential, and, if it
  leads its side of a split, takes writes with none, which merge back. It
  still refuses to create a token. The window lasts until the node merges
  with a peer that holds the password: seconds, once they are connected.

### Public services

| Service | Calls |
|---|---|
| Setup | Report whether an admin password is set, and whether the setup form is to be shown. Set the first admin password, with no code. Set a new one with the setup code that `homestead reset-password` printed. |
| Auth | Log in, log out, change password. |
| Tokens | Create (the token is returned once), list, revoke. |
| Cluster | Cluster fingerprint, current leader, CA certificate. |
| Nodes | List, get, approve, reject, remove, change name or priority. Watch: a stream of membership, leader, and usage changes. Usage history for a node. |
| Secrets | Set, delete, list names. |

Scopes: `read` allows the list, get, and watch calls. `write` adds every
change. `shell` is defined and unused.

### Node-only services

Join exchange, heartbeat, merge, live replication, certificate renewal,
wrapping a data key for the leader (section 8), member list for workers,
leaving (section 12), issuing a setup code, and forwarding.

**Issuing a setup code.** This is how `homestead reset-password` works on a
leader-eligible node that does not lead.
- The node asks the leader, which generates the code, stores its hash, and
  returns the code.
- The leader answers only a caller its view ranks, and never relays the
  call. A worker, and any node the view does not rank, is refused.
- This is the one node-only call that leads to admin rights. It gives a
  ranked node nothing it does not already have:
  - it holds the store, the data key and every system secret;
  - as leader, it could write the password hash itself.
- A machine set to `never` is never ranked, so it can never make this call.

### Forwarding

- A leader-eligible node answers reads from its own copy of the store. A
  read may be slightly behind the leader.
- A node that is not the leader forwards writes to the leader. A worker
  node has no store, so it forwards every public call.
- **A forwarding node passes the caller's own credential along unchanged:**
  the session cookie, the API token, or the password or setup code being
  submitted. The node that answers the call checks that credential itself,
  every time, exactly as if the caller had connected to it directly.
- No call lets a node state who a caller is or what they may do. A node
  certificate proves only that the sender is a member, and a member has no
  admin rights. This keeps the architecture's rule that a node certificate
  cannot be used to act as the admin, including for a machine the user set
  to `never` because they trust it less.
- The forwarding node also passes the caller's network address. It is used
  only for slowing down failed logins, which the answering node does.

### Setup and login

- `homestead init` makes an open cluster ("Who can call what"), and prints
  no setup code (owner, 2026-12-04).
- The web page of an open cluster shows the cluster with no login, under
  the red banner. Its Set password button sets the first admin password,
  with no code, and the page then asks to log in with it. If a password was
  set elsewhere first, the page says so instead, and that if it was not
  the user's, `homestead reset-password` on a node gives a setup code to set
  a new one.
- `homestead reset-password` generates an eight-character setup code, stores
  its hash as a system secret, and prints it. While a code is outstanding,
  the web page shows the setup form. Completing it with the code sets a new
  admin password, ends every session, and destroys the code.
- Logging in creates a `session` record and sets a cookie that scripts
  cannot read, is sent only over HTTPS, and is never sent on cross-site
  requests. Sessions last 30 days and are stored in the store so they
  survive a change of leader.
- Failed logins are slowed down per source address, with an overall limit
  on attempts per second.

## 16. Web page

Built as described in the architecture document and embedded in the binary.
The core delivers these screens, in the final layout's frame (header with
cluster status, sidebar):

- **Open banner:** while no admin password is set, a red banner across the
  top says that anyone who can reach the page can manage the cluster, and
  its button sets the first password (owner, 2026-12-04).
- **Setup:** after `homestead reset-password`, enter its code and choose a
  new password.
- **Login.**
- **Overview:** a banner for each pending node with its short code and
  approve and reject buttons; the node list with role, state, and live
  usage with a small trend graph. A banner when there is no leader or any
  pair of nodes is skewed.
- **Node detail:** the node's own address, fixed facts, usage history, name and priority settings,
  remove. Removing a leader-eligible node shows the warning from section
  12.
- **Settings:** API tokens, change password, the CA fingerprint, download
  the CA certificate.

The sidebar shows only the areas that exist. It updates live from the watch
stream.

## 17. Testing

### Seams

Three things are reached only through interfaces so tests can replace them:
the clock, discovery, and the network dialer. These exist for testing, not
as fallbacks; the daemon has exactly one real implementation of each.

### Unit tests

- Version stamps: ordering, behaviour with a clock behind and ahead, the
  10-minute refusal.
- Merge: property tests that it is commutative, associative, and
  idempotent, including the removal and deletion rules.
- Rank ordering and leader choice from a given set of heartbeats.
- The short-code exchange, including a substituted key producing different
  codes and a false reveal being rejected.
- Secret encryption, including a ciphertext moved to another name.
- Key wrapping, including a wrap presented for another node or key id.

### Cluster tests

Several daemons run in one test process on loopback, with injected
discovery, a controllable clock, and a dialer that can cut the link between
any two nodes. Required scenarios:

1. Three nodes form a cluster; the lowest rank leads.
2. The leader stops; another takes over; the store is identical.
3. A better-ranked node joins and takes over only after probation.
4. A split produces two leaders; each side accepts different writes; after
   healing, all stores are identical and follow the merge rule.
5. A node removed on one side of a split stays removed after healing.
6. A removed node's connections are refused.
7. A join with a tampered exchange shows mismatched codes.
8. A record stamped far in the future is refused and the peer is marked
   skewed.
9. A worker promoted to leader-eligible receives the key, syncs, and can
   lead.
10. A node with an expired certificate renews; a removed node cannot.
11. A member forwards a write with no credential, and with another
    caller's scope claimed; both are refused.
12. A node whose clock is 20 minutes off: the pair is marked skewed, the
    other nodes still elect a leader, and the pair merges once the clock is
    corrected.
13. A node that wrote records with a future clock discards its store and
    re-syncs after correction.
14. Demoting the leader hands off first; no write is lost. Demoting or
    removing the last leader-eligible node is refused.
15. A node that leaves and joins again has a new UUID and is approved as a
    new node; its old record stays `removed`.
16. A promoted worker obtains the data key only by unwrapping its own
    record.
17. Removing or demoting a leader-eligible node deletes its wrap, and it
    receives no further store records.
18. (Withdrawn: it tested key rotation, which the owner dropped on
    2026-12-03. The number is kept so later numbers do not move.)
19. A certificate signed by the CA for a member's UUID but with a different
    public key is refused.

### On real machines

A written checklist run by hand on three machines, at least one Linux and
one Mac: install, init, setup, join by discovery, join by address, approve,
see usage, unplug the leader, plug it back in.

## 18. Risks to check first

These are assumptions the design depends on. Each should be tried in
isolation at the start of the build. If one fails, stop and bring it back
to the owner; do not work around it.

1. **mDNS on macOS.** A pure-Go mDNS library must work alongside the
   system's own responder, and must be able to announce `homestead.local`
   as an address record that Macs, Linux machines, and phones resolve.
   (Checked 2026-12-03: `brutella/dnssd` does this as a unique record; a
   shared record is not possible. See section 10.)
2. **Two TLS behaviours on one port.** Selecting the certificate
   requirement by server name, with Connect streaming over HTTP/2 between
   nodes, and no certificate prompt in Safari, Chrome, or Firefox.
3. **Apple GPU usage through `ioreg`** on current macOS without extra
   privileges.
4. **Battery and wired-or-wireless detection** on Linux and macOS without
   cgo.
5. **Post-quantum TLS with browsers** (added 2026-12-03 with the owner's
   post-quantum requirement). Three checks:
   - A server limited to TLS 1.3 and hybrid ML-KEM groups, holding both an
     ML-DSA certificate and an ECDSA web certificate, completes a handshake
     with current Safari, Chrome, and Firefox, each shown the ECDSA
     certificate.
   - Homestead's own client, using `tool.homestead.internal`, is shown the
     ML-DSA certificate.
   - A client limited to classical groups is refused.

## 19. Left to the builder

- Package layout and internal interfaces.
- The exact protobuf messages and field names.
- bbolt bucket layout.
- The mDNS library, subject to risk 1.
- Argon2id parameters, sized so a Raspberry Pi 4 hashes in under a second.
- Login slow-down curve.
- The visual styling of the bare web page.
- Service unit and launchd file contents.
- Build tooling (`make` or similar) that runs code generation, the UI
  build, and the Go build. Generated protobuf code is committed; the built
  UI is not.

**Go module path:** `github.com/szatmary/homestead` (given by the owner).

## 20. Decisions and who made them

### Decided by the owner

- Approach A.
- Secrets live in the same embedded database as everything else.
- No shared master key file. The data key is wrapped per node in the
  store.
- Everything inherited from the approved architecture document.
- No data-key rotation (2026-12-03). This replaces the earlier "automatic
  data-key rotation stays" and the designer's automatic and manual
  rotation.
- A new cluster is open until its first admin password is set, under a red
  banner on the web page (2026-12-04). This replaces the setup code that
  `homestead init` printed; the setup code remains for
  `homestead reset-password`.

### Designer's calls, accepted with this document's approval

- The technology choices in section 4.
- One binary with subcommands; local commands over a root-only socket.
- An explicit `homestead join` command instead of joining automatically.
- Port 7443 for everything; port 443 left for the proxy project.
- Telling nodes and browsers apart by TLS server name.
- The commit-then-reveal short-code exchange with a six-digit code.
- Priority levels `prefer`, `normal`, `avoid`, `never`, with `never` as the
  default for machines with a battery.
- The capability tier thresholds.
- Heartbeat every 2 seconds, down after 10, probation 60 seconds.
- Removal of a node is permanent and beats later edits in a merge.
- Deletion markers are never purged.
- Refusing stamps more than 10 minutes in the future.
- Clock skew detected from heartbeats and treated as a cut link between
  that pair only.
- A node that wrote with a future clock discards its store and re-syncs.
- A forwarded call carries the caller's own credential; no node can assert
  a caller's identity.
- The last leader-eligible node cannot be demoted or removed, and a leader
  hands off before it is demoted or removed.
- A new identity on every join; `leave` tells the cluster; `--force` and
  `--destroy-cluster` for the exceptional cases.
- The command-line tool confirms the CA fingerprint on first login and
  verifies against it afterwards.
- Nodes check a peer's public key against the member list, so the CA key
  alone cannot impersonate a member.
- A separate hybrid ML-KEM-768 + X25519 key pair per node for unwrapping,
  kept in `node.key` (post-quantum, owner's requirement).
- Two CAs: an ML-DSA cluster CA for node identity and an ECDSA web CA
  only for what browsers see. The public port picks the certificate by the
  server name: `tool.homestead.internal` (Homestead's own programs) gets
  ML-DSA, and every other name gets the web certificate.
- One data key per cluster, identified by a random id; one leader
  housekeeping task keeps the wraps consistent.
- No replacement of the CA in the core.
- Writes are acknowledged once on the leader's disk.
- Certificates valid 30 days, with renewal allowed after expiry for
  approved members.
- All members hold the member list, including workers.
- `homestead.local` as a unique record owned by one leader at a time
  (chosen by the owner on 2026-12-03 after the shared-record check failed).
- Browser sessions stored in the store, lasting 30 days.
- GPU sources: Nvidia and AMD on Linux, Apple silicon on macOS.
- No activity record in the core.
