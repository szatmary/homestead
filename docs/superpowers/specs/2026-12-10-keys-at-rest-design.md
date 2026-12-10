# The cluster's keys at rest: design

Status: draft for the owner's approval, 2026-12-10.
Parent: `2026-12-02-homestead-architecture-design.md` (section 6, "Leader
election"; section 7, "Store"; section 8, "Security"; section 9,
"Secrets"). It sits beside the no-root design
(`2026-12-10-no-root-design.md`) and does not depend on it.

## 1. Intent

A machine that is stolen, thrown away, or kicked out of the cluster should
give away as little as possible. Today every node on the owner's cluster
holds the whole store, and the store is readable on its disk.

- On 2026-12-10 the owner set the rules for a removed node:
  - **Kicked while online:** it removes everything.
  - **Kicked while offline:** assume it is powered off. The disk's own
    encryption protects what is on it.
  - **Stolen:** Homestead can do no more than any other OS.
- The owner then asked for three things:
  - the store encrypted at rest;
  - a **Store CA** checkbox for each node, in an overview on the Nodes page.
    Only nodes that store the CA can lead;
  - a default from the node's disk: on if the disk is encrypted, off if not.
    If a node has the box on with a disk that isn't encrypted, the page
    warns.

## 2. What is true today

Checked on the test cluster and in the code on 2026-12-10.

- **The store is bbolt**, one file, `store.db`, in the data directory.
  - Each record has a kind, a name, a value (protobuf bytes), a timestamp,
    and the flags "deleted" and "sticky".
  - Only a secret's value is encrypted: XChaCha20-Poly1305 under the
    cluster's data key (`internal/secrets`).
  - Everything else is plain. Container definitions, which can hold
    passwords in `Environment=`, are readable on a node's disk.
- **bbolt doesn't clear freed pages.** Containers removed that morning were
  still readable in a Pi's `store.db`.
- **Every leader-eligible node holds the store and its own wrapped copy of
  the data key.** That copy is unwrapped with the node's private key, which
  is on the same disk. So the disk of any eligible node opens every secret,
  the CA key among them. Architecture §9 says so: this protects backups and
  store dumps, not the machine.
- **Every node on the test cluster is eligible**, the default, so all seven
  hold the store.
- **None of the seven has an encrypted disk** under the data directory:
  five SD cards, one NVMe drive, one SATA drive, all plain partitions.
- **A kicked node that is online already removes everything.** It removes its
  containers and closes the store. It then deletes its identity, private key,
  certificates, member and peer lists, and store (`Core.removed`,
  `nodefiles.WipeCluster`). A node kicked while offline does the same when it
  comes back and is refused.
- **"Never lead" exists** as the priority `NEVER`. A node set to it is
  demoted to a worker, and drops its store.
- **A machine with a battery joins at `NEVER`** (cluster-core §11: "a
  laptop leaves the house").
- **The data key is never replaced** (owner, 2026-12-03; cluster-core §8).
  Architecture §9's body still said it was replaced when an eligible node
  was removed or demoted; that stale text is corrected with this design.
- **Container definitions are on disk outside the store too:** in each
  node's quadlet file, and in Podman's own state. The first-workload design
  says so (§6.8, "Environment values are not secret"), and the editor says
  so under the Environment field.

## 3. Goals

- **The whole store is encrypted at rest.** Every record's value is sealed
  under the data key.
- **The Nodes page shows each node in an overview** with a **Store CA**
  checkbox. Only nodes with it on can lead.
- **Homestead detects whether each node's disk is encrypted** and shows it.
- **The checkbox defaults from the disk.** If the box is on and the disk is
  not encrypted, the page warns.

## 4. Non-goals

- **Protecting a running machine from root.** Root on a node that stores the
  CA controls the cluster, as today.
- **Erasing data from flash.** Deleted files stay readable on an SD card or
  SSD until the card reuses the space, and wear-levelling means software
  can't overwrite them reliably. Disk encryption covers this, per the
  owner's rule.
- **Doing more after a theft.** Homestead doesn't re-issue the CA or rotate
  secrets when a machine is stolen. The owner's rule: no more than any other
  OS.
- **Unlocking disks.** Homestead doesn't set up disk encryption, or unlock
  it at boot.
- **A new data key.** The data key is never replaced (owner, 2026-12-03).
  Under the owner's rules a new key would protect little: a removed node,
  or one with its box turned off, never receives the store again, and every
  disk that holds a later copy also holds the key that opens it.
- **Container definitions outside the store.** "At rest" here means the
  store, the owner's "synced DB". Quadlet files and Podman's own state keep
  container definitions, `Environment=` values included, in plain text, as
  today. Secrets for workloads, a later design, are the place for values
  that must stay secret. The editor's note under Environment stays.

## 5. Anti-goals

- **A passphrase at boot.** Nodes start unattended (architecture §9).
- **A node with the box off that keeps a key on disk.**
- **A default that leaves no node able to lead.**

## 6. Approaches

### Encrypting the store

- **A. Seal every record's value under the data key (chosen, my call).**
  - It is the mechanism secrets already use.
  - Syncing and merging compare only names and timestamps, never values, so
    neither changes.
  - Old values in bbolt's free pages become ciphertext.
  - Names stay readable: node IDs, container names, setting names.
- **B. Encrypt the whole file, page by page (not chosen).** bbolt has no
  hook for it, so Homestead would need its own storage layer.
- **C. Rely on the OS's disk encryption (not chosen).** None of the
  owner's machines has it, and a Pi can't unlock it without a person at
  boot.

### Which nodes hold the key

- **The owner's Store CA checkbox (chosen by the owner).** There are two
  kinds of node. A node with the box on keeps the store and the key. A
  node with the box off keeps neither.
- **A key held in memory only (my earlier suggestion, not chosen).** Eligible
  nodes would keep the encrypted store but fetch the key from a peer at
  each start. It adds a third kind of node, and someone must still keep the
  key on disk for a full power cut. The owner's two kinds are simpler.

## 7. Design

### 7.1 Store CA is leader-eligibility

- **Box on:** the node keeps a copy of the store and its own wrapped copy of
  the data key, on its disk. It can open every secret, the CA key included,
  and it can lead. This is today's leader-eligible node.
- **Box off:** the node is a worker. It keeps no store and no data key. It
  gets its own assignments, and only the secrets its own containers use,
  held in memory (architecture §9). It cannot lead.
- **The checkbox replaces "never" (my call).** The priority menu keeps
  "prefer", "normal" and "avoid", which order the nodes that store the CA.
  "Never" goes. A stored record whose priority is `NEVER` reads as box off.
- **Changes are what happens today when the priority changes to or from
  "never":**
  - turning the box on promotes a worker: it builds its store copy, gets its
    wrapped key, and becomes eligible after probation;
  - turning it off demotes the node: it deletes its store copy and its
    wrapped key. The data key stays the same (section 4).

### 7.2 Defaults

- **A node that joins:** the box is on if its disk is encrypted, and off if
  it isn't, or if Homestead can't tell. The value is set when the node is
  approved, and the approval shows it.
- **A machine with a battery joins with the box off, whatever its disk**
  (my call). This keeps today's rule (cluster-core §11): a laptop leaves
  the house. The owner can turn it on.
- **The node that creates the cluster** (`homestead init`): on, whatever its
  disk. It made the CA, and a cluster needs a node that can lead. It shows
  the warning if its disk isn't encrypted (my call; with the owner's
  default alone, a cluster of plain disks, like the owner's, would have no
  leader).
- **Existing clusters keep what they have.** A node that is eligible today
  is on; a node at "never" is off.

### 7.3 The last node that stores the CA

- **The page refuses to turn off the last one** (my call), saying: "At least
  one node must store the CA: turn it on for another node first."
- **The API refuses the same**, with `FailedPrecondition` and that message.

### 7.4 Detecting an encrypted disk

Each node works out whether its data directory's filesystem is on an
encrypted device:

- **Linux:** find the block device under the data directory's filesystem.
  Walk down its device stack through `/sys/class/block/<dev>/slaves`. The
  disk counts as encrypted if any layer is a dm-crypt device, one whose
  `dm/uuid` starts with `CRYPT-`. This covers LUKS directly on a partition,
  and LUKS under LVM.
- **macOS:** the data directory's APFS volume has FileVault on.
- **The answer is one of:** encrypted; not encrypted; or can't tell, with
  the reason. "Can't tell" counts as not encrypted for the default and the
  warning.
- **It travels in the heartbeat**, not in the node facts saved at join, so
  that it stays true if the owner encrypts a disk later.
- **Reading `/sys` needs no root**, so the no-root design doesn't change it.

### 7.5 The Nodes page

The Nodes list becomes an overview, one row per node:

| Column | Shows |
|---|---|
| State | the dot it has today |
| Name | links to the node's page, as today |
| Role | "leader", "stores the CA", or "worker" |
| Disk | "encrypted", "not encrypted", or "can't tell" (the reason in a tooltip) |
| Store CA | the checkbox |
| Version, usage | as today |

- **Clicking the checkbox asks first** (my call), naming what happens:
  - **on:** "<node> will keep a copy of the store and the key to the
    cluster's secrets on its disk." If its disk isn't encrypted, it adds:
    "Its disk isn't encrypted: anyone who takes the disk can read them."
  - **off:** "<node> will delete its copy of the store, and stop being able
    to lead."
- **The warning.** A node with the box on and a disk that isn't encrypted
  shows a flag on its row: "CA on an unencrypted disk". Its own page says,
  under Machine: "This node stores the cluster's CA key and secrets on a
  disk that isn't encrypted. Anyone who takes the disk can read them."
- **The warning is not a problem in the top bar** (my call). It is a choice
  the owner made, not something broken. A cluster of plain disks would
  otherwise show a problem forever.
- **Each node's own page** shows the same checkbox and disk line, in place of
  "never" in the priority menu.

### 7.6 Upgrading a cluster

Nodes are updated one at a time. A node running an older version can't
read a sealed value, and it checks every value it receives, so it would
refuse every batch a newer node sends it.

- **Sealing waits for the cluster** (my call).
  - Nodes go on writing plain values until every *connected* node that
    stores the CA says, in its heartbeat, that it can read sealed values.
  - The leader then records a cluster setting, "the store is sealed", once.
  - From then on every node writes sealed values, and seals its own copy of
    the store in place.
- **Sealing in place keeps each record's timestamp** (my call). It isn't an
  edit: an edit would beat real changes made on the other side of a network
  split. So nothing replicates the sealing. Each node that stores the CA
  seals its own copy, and the copies still compare equal.
- **Each value says whether it is sealed.** Once a node has sealed its
  store, it seals any plain value it receives before keeping it. Plain
  values can only come from a node that hasn't yet heard the setting, and
  none reaches the disk of a node that has.
- **A node that stores the CA, and was off through the whole update,**
  comes back on an older version. It can't read what its peers send. The
  error names the version it needs, and the page's version column shows
  that it is behind. Updating it fixes both.
- **Workers are unaffected.** They never read the store; a node that
  stores the CA opens what they need and sends it over the cluster's mutual
  TLS.

### 7.7 Encrypting every record

- **Every value is sealed under the data key,** bound to the record's kind,
  its name and the key's ID. There is one data key (section 4). A value the
  node can't open is an error that names the key, never skipped.
- **Plain:** each record's kind, name, timestamp and flags. Syncing and
  merging need them, and the digest that compares two stores already leaves
  values out.
- **Two kinds of record stay plain** (my call):
  - **the wrapped data keys,** since a node needs its own to open the rest.
    Each is already wrapped to one node's public key;
  - **node records.** A node reads them before it can hold its wrap:
    - to check every peer that connects;
    - to decide whether a peer may merge with it;
    - to check each record it receives;
    - to build its first store when it is approved or promoted.

    They hold names, host names, public keys, priority, state and facts, but
    no secrets.
- **Secrets are sealed once, not twice.** Their records become ordinary
  sealed records (how is left to the builder).
- **Once its store is sealed, each node compacts its own copy** (my call).
  It copies bbolt to a new file and replaces the old one, so the old plain
  pages go. Without this, the plain values from before would stay in free
  pages until bbolt reuses them.

### 7.8 Removing a node: the owner's rules

- **Online:** the node removes everything, as today (section 2).
- **Offline:** nothing more is done. When it comes back it is refused, and
  removes everything then.

## 8. Testing

**Unit tests:**
- disk detection over fake `/sys` trees: a plain partition; LUKS on a
  partition; LUKS under LVM; a device the walk can't read ("can't tell");
- sealing and opening every kind of record, and refusing a value the node
  can't open;
- node records and key wraps staying plain;
- the gate: plain values while a connected node that stores the CA can't
  read sealed ones; the setting once all can; sealed writes after it;
- sealing in place keeps every timestamp, and two sealed copies still
  compare equal;
- a plain value received after sealing is sealed before it is kept;
- compaction leaves no plain value in the file;
- the defaults at join (encrypted disk, plain disk, can't tell, battery)
  and at init;
- refusing to turn off the last node that stores the CA;
- the page's column, flag, confirmations and refusal.

**On the test cluster:**
- update the nodes one at a time; replication keeps working throughout,
  and the store is sealed once the last node that stores the CA runs the
  new version;
- after that, `strings store.db` on a Pi shows no container definition;
- every node shows "not encrypted", and the init node shows the warning;
- turning the box off on a Pi deletes its store, and the Pi still runs its
  containers;
- turning off the last node that stores the CA is refused.

**Not run:** an encrypted disk on a node, because none has one. The unit
tests cover detection. A LUKS loop device on a Pi could cover it later.

## 9. Left to the builder

- **The record:** how the node record keeps the checkbox, given that
  records at `NEVER` must read as off.
- **The heartbeat:** how a node says it can read sealed values.
- **The marker:** how a value says whether it is sealed.
- **Secrets:** how secrets stop being sealed twice (7.7).
- **The macOS check for FileVault.**
- **Removal and leaving:** check that removing, or leaving with, the last
  node that stores the CA is refused, as turning its box off is.
- **Wording:** every message, in the house style.

## 10. Decisions

| Decision | By |
|---|---|
| A node kicked online removes everything; offline, its disk's encryption protects it; a stolen machine gets no more than any OS gives | owner, 2026-12-10 |
| The store ("the synced DB") is encrypted at rest | owner, 2026-12-10 |
| A Store CA checkbox for each node, in an overview on the Nodes page; only nodes that store the CA can lead | owner, 2026-12-10 |
| The checkbox defaults on for an encrypted disk, off otherwise; a warning when it is on for a disk that isn't encrypted | owner, 2026-12-10 |
| The data key is never replaced | owner, 2026-12-03 |
| Seal every value, not the whole file | my call |
| Node records and key wraps stay plain | my call |
| Container definitions outside the store stay as they are, until secrets for workloads | my call |
| The checkbox replaces "never"; prefer, normal and avoid stay | my call |
| The node that creates the cluster stores the CA whatever its disk | my call |
| A machine with a battery joins with the box off, as today | my call |
| The last node that stores the CA can't be turned off | my call |
| "Can't tell" counts as not encrypted | my call |
| Disk encryption travels in the heartbeat | my call |
| The checkbox asks before it changes anything | my call |
| The warning is not a problem in the top bar | my call |
| Sealing waits until every connected node that stores the CA can read sealed values | my call |
| Sealing in place keeps timestamps; each node seals and compacts its own copy | my call |
